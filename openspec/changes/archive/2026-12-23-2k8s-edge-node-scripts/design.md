# Design

[v] checked in the code, [i] inferred, [?] a decision that is open.

## Who does what

| | Upgrade of a 2k8s-edge node | Conversion from KubeEdge, or back |
|---|---|---|
| Runs | anywhere with kubectl | on the host, as root |
| Gets to the node | the Node's annotation, through the tunnel | the caller brings it there: before the conversion the node has no agent of ours |
| One node | cordon, drain if asked to, host step, target, wait, uncordon | checks, downloads, a try of the hub, the switch, a wait for the kubelet |
| The caller | which nodes, in which order, stop at a failure, the report | the same, and cordon, drain, the bootstrap token, and `node.sh` for the Node |
| If it fails | the agent goes back to the versions of before | the host runs edgecore again |

**Why not one script for both:** the way to the node differs. A KubeEdge node has nothing that takes a target from the cluster; a Job
of 2k8s-hub did that, at the price of a privileged pod, an image, and rights in the hub to make both.

## What a script must be

- **Safe to interrupt anywhere, and to run again.** It marks its own cordon with `2you.io/upgrade-cordon`, and never lifts another's.
- **For one node**, so that a caller can stop between two. It never picks nodes.
- **With the caller's rights**, not the hub's: who may drain a node may upgrade it.
- **Told apart by exit code**, the same codes in all three. A pipeline must not read logs for that.
- **POSIX sh**, without jq.

## The three scripts

| In `2k8s-edge-deploy-<version>.tar.gz` | Runs | Needs beside it |
|---|---|---|
| `scripts/upgrade-node.sh` | anywhere with kubectl | nothing |
| `kubeedge/node.sh` | anywhere with kubectl | nothing |
| `kubeedge/convert.sh` | on the host, as root | the files of `node/`, in `../node` or its own directory |

The package `2k8s-edge-node` gets `convert.sh` too, called as `2k8s-edge-node convert ...`: it has all that this script needs. The two for kubectl do not
belong on an edge host, and stay out of it.

**Output**, on stdout only, one `key=value` per line, `reason` last; progress goes to stderr. Unknown keys must be ignored.

| Exit code | `upgrade-node.sh`, `node.sh` | `convert.sh` |
|---|---|---|
| 0 | done, or it was so already | done, or it was so already; the check passed |
| 1 | anything else: the state is unknown | the same |
| 2 | refused, nothing was changed | the same |
| 3 | failed; the node has the versions of before, or was asked to go back to them | failed; the host is on the side of before |
| 4 | not ended: out of time or stopped, and the node may still be at work | still at work |
| 5 | not reachable, nothing was changed | - |

255 is ssh's own and never used.

## `upgrade-node.sh`

```
upgrade-node.sh --node <name> --build <build> --kubelet <version> --kube-api <version> [--containerd <version|host>] [--runc <version|host>]
    [--id <id>] [--drain] [--evict-daemonsets <taint key>] [--drain-timeout 10m] [--node-timeout 20m] [--settle 30s]
    [--host-step <revision>] [--host-step-template <namespace>/<name>] [--repair | --no-wait]
upgrade-node.sh release --node <name> --id <id>
```

stdout: `state=done|refused|failed|unfinished|unreachable|unknown`, `node=`, `id=`, `reason=`. kubectl's own options come from `KUBECONFIG`.

1. **Look.** Refuses (2) what is no 2k8s-edge node, a build or version without sums in `edge-artifacts`, a PodTemplate of another revision, and
   containerd or runc without `--drain` and `--evict-daemonsets`, with `--repair`, or on a node whose agent cannot change them; also `--evict-daemonsets` without `--drain`, as the taint would take off all pods at once,
   and `--no-wait` with `--drain`, `--repair` or `--host-step`. No tunnel, or not Ready: 5; a node that has just joined gets a minute to have `EdgeConnected`, and one that has a target of an earlier run 6 minutes, as a way back takes up to 5. An `<id>` whose target
   has failed on the node: 3 at once. If the versions and the step are current, it only sets the
   label `2you.io/version`.
2. **Cordon**, with `2you.io/upgrade-cordon=<id>`; one without that annotation is someone else's and stays. Then `kubectl drain`, only with `--drain` and only
   if a version changes. An `<id>` has 1 to 128 of `A-Z a-z 0-9 . _ : / -`. A pod without a controller: 3, before any pod is evicted. PodDisruptionBudgets are waited for until `--drain-timeout`.
3. **DaemonSets off**, with `--evict-daemonsets`: the NoExecute taint, and which of them were Ready in the annotation `<key>-daemonsets`.
   The value of the taint is `upgrade-<checksum of the id>`: a kubelet can write annotations, but no taints. With another value it is someone else's: 2.
4. **Host step**, if the node has not had that revision: a Job from the PodTemplate, pinned to the node, with a deadline and without a second try. The script
   checks the template, waits, and writes the label `.../host-step` only after a success; a kubelet cannot write it.
   Its pod tolerates every taint, and a cordon does not matter to it.
5. **Target**. Before it, the versions that the node had are noted in the annotation `edge.2you.io/version-before`, once: a run that takes over does not write it again. The target has the `<id>`, so that an older `failed-target` does not count. Waits until the node reports the versions and is Ready.
   `RolledBack`, `FetchFailed` and `DigestMismatch` end it with the agent's reason; the target is then set back to the versions noted,
   not to those that the node reports, which may be half of the target. The note goes when the node is done or has its old target.
6. **Back**: the taint goes, the DaemonSets that were Ready must be so again and stay so for `--settle`, else 4, then the label with the build, then uncordon.

`--repair` goes on with a node that has a tunnel but is not Ready: other versions may be what it lacks. It neither drains nor runs the host step, as nobody would
take the pods off. `--no-wait` sets the target and ends with 4, for a node without a tunnel too: the agent applies it when the node is back [v: it reads
the Node at each connection]. Neither is a default. Without an `--id` the script makes one and prints it.

| Stopped | What is left | The next run, with the same `<id>` or another |
|---|---|---|
| TERM or INT before the target | nothing: it uncordons and takes the taint off; pods that were evicted are elsewhere | from the start |
| TERM or INT after it | the target; uncordoned; the agent ends or goes back by itself | sees the versions, or waits for them |
| TERM or INT during the host step | uncordoned; the Job goes on | waits for that Job first |
| KILL, or the machine is gone | the cordon and the taint with their annotations, perhaps a Job, or the target and the versions of before | takes them over; waits for the Job that is there |

`release` takes off the cordon and the taint of an `<id>`, and nothing else: for the last step of a pipeline. It knows the cordon by its annotation and the taint by its value, and refuses (2) a
node that is no 2k8s-edge node.

## `convert.sh`

```
convert.sh check  2k8s-edge|kubeedge -f <values>                              changes nothing that runs
convert.sh start  2k8s-edge|kubeedge -f <values> --id <id> --until <epoch>    returns once the switch runs, with 4
convert.sh status [--wait <seconds>]                                          at any time, after a reboot too
```

- **Values**: a file with `KEY=value`, those of `join.sh`, and `SUMS`, a file with the sums. `KUBE_API` is always a file; `KUBELET` is one, or
  `KUBELET_VERSION` is downloaded. `NODE_NAME` must be the name that edgecore runs as: 2 otherwise. The bootstrap token comes on stdin of `check` and `start`, is in no argument and no output, and is deleted from the host at every end.
- **stdout**: `side=2k8s-edge|kubeedge|none`, `state=checked|none|running|done|refused|failed|unknown`, `phase=`, `to=`, `id=`, `reason=`.
- **`check`** looks at the sums, the room on the disk, containerd's config and, for `2k8s-edge`, tries the hub with the token while edgecore runs. For
  `kubeedge` the files saved at the conversion must be there and edgecore's certificate valid. A host that never was KubeEdge's: 2.
- **`start`** does the same checks, then starts a systemd unit that the end of ssh does not stop. The same `<id>` again starts nothing and answers as `status`;
  another one while a switch is at work is refused. `status` on a host that had none ends with 2, and with 1 if the host has switched but its kubelet does not run on. A failed one is tried again with a new `<id>`. `--until` includes 5 minutes for the way back.
- **The node agent changes nothing** while the switch runs: it looks for `/run/2k8s-edge-convert`.
- **Phases**: `prepare`, `stopped` (the old side is stopped, the new one not up), `join`, `ready` (waits for the node to be Ready), `back`, `settle`.

| Stopped | What the host runs |
|---|---|
| `check`, or `start` before its unit runs | as before |
| The shell or ssh, after that | the unit goes on; `status` says how it ends |
| The unit fails, or `--until` is reached | the side of before |
| A reboot half way | the side of before; `status` says failed, and why |
| The cluster was not told, as the caller is gone | the switch waits for the Node to be of the new side, so the host goes back at `--until` |

## `node.sh`: the Node around a conversion

What to change on a Node is more than two commands, and is knowledge of 2k8s-edge, not of the caller:

```
node.sh renew     --node <name> --copy <namespace>/<ConfigMap>                                  a new Node without a podCIDR
node.sh 2k8s-edge --node <name> [--labels <a=b,...>] [--taints <a=b:NoSchedule,...>]             the labels of the new side
node.sh kubeedge  --node <name>                                                                 the labels of before
```

- **`renew`**, for a drained node that KubeEdge still runs. It writes the Node to the ConfigMap, deletes it if it is still that one (UID and resourceVersion),
  waits until its ClusterObjectSync is gone for a second while there is no Node, and creates it with all else it had. Then the
  ConfigMap goes. Run again, on any machine, with or without a Node, it goes on where it stopped; a Node that edgecore has made in between is replaced too. The old
  podCIDR is noted in a label that a kubelet cannot write: else a node could ask for the podCIDR of another. It refuses a node that is not drained, has finalizers
  or more than one podCIDR.
- **`2k8s-edge`** notes what the node lacks in the annotation `edge.2you.io/conversion`, whose hash is in a label that a kubelet cannot write, and sets it: labels, taints, `capability.2you.io/edge-agent`, and `edge.2you.io/pod-cidr-pending` until `2k8s-hub` has given a podCIDR.
- **`kubeedge`** takes off what was added, the conditions that nobody writes any more, and what only a 2k8s-edge node has. If the node has no podCIDR, it gets the noted one again.

## A conversion, from the caller's side

1. Once: 2k8s-edge beside KubeEdge, the build in `edge-artifacts`. DaemonSets of either side select their nodes by `capability.2you.io/edge-agent`.
2. A bootstrap token for this node, valid as long as `--until`. `convert.sh check`.
3. Cordon and drain, and take the pods of DaemonSets off with a `NoExecute` taint of the caller's. `node.sh renew`, if the node needs another podCIDR.
4. `convert.sh start`. At the phase `stopped`, `join` or `ready`: `node.sh 2k8s-edge`. It may come after the new kubelet has written its version: a Node of KubeEdge has the labels
   `node-role.kubernetes.io/edge` and `node-role.kubernetes.io/agent` from KubeEdge's kubelet [v]. Before it the kubelet gets its client certificate, which Kubernetes itself signs, but `2k8s-hub` keeps the requests for the serving ones
   waiting, and looks at them again [v]. The switch ends only when the Node is of the new side too.
5. `convert.sh status --wait` until it has ended. 0: uncordon. 3: `node.sh kubeedge`, then uncordon.
6. `upgrade-node.sh` with the same versions for the host step and the label with the build.

Back: drain, `convert.sh start kubeedge`, `node.sh kubeedge` at the same phases, or `node.sh 2k8s-edge` if it fails.

## NodeGroups and the count of KubeEdge's nodes

Decided 2026-12-23:

- **`2k8s-hub` keeps NodeGroups and sites in step**, with its rights to `nodegroups` alone (list, watch, create, patch), in `2k8s-edge-kubeedge.yaml`, and only
  while there is a KubeEdge node. It is no walk over nodes: sites change and nodes join at any time, and a script would have to run after each.
- **The count is gone**, with ConfigMap `kubeedge-nodes`: `kubectl get nodes -o wide | grep -e -kubeedge-` says it, and only the caller knows whether a switch is at work.

## A new podCIDR

Nobody can change the podCIDR of a Node, and one that kube-controller-manager gave may not be of a range that `2k8s-hub` gives. The new Node has none, and `2k8s-hub` gives it one
once it is a 2k8s-edge node. As today, this needs `--allocate-node-cidrs=false` at kube-controller-manager: with podCIDRs outside of its
`--cluster-cidr` it does not start again. KubeEdge's node has no podCIDR in between, so its CNI must not need one while the node is drained [i].

## What the hub has lost

`pods/eviction`, Jobs, PodTemplates, `create` for Secrets in `kube-system`, create and delete of Nodes, ClusterObjectSyncs, the maintenance taint, and all
policies that only bound these. `2k8s-edge-host-step.yaml` goes; who may create pods in the namespace of the PodTemplate is root on the nodes, as before.

## Rejected

- **Both, the CRD and scripts**: two ways to one end, and the hub keeps the rights.
- **A CRD of its own for conversions**: they are done once for each node, by people who have a rolling upgrade.
- **A script that goes over all nodes**: the caller does that already, and stops, reports and resumes in its own way.
- **Waiting in `stopped` for a word from the caller**: a second way to hang, and requests for certificates wait anyway.
- **The label of a 2k8s-edge node before the switch**: its DaemonSets would start beside edgecore.
