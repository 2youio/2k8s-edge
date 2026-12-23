# Design

## Who does it: the node agent

It has all that is needed [v, `internal/agent`]: downloads that go on after a break, sums from the cluster, a state file
that survives a power cut, and a rollback that needs no core. It runs under systemd, apart from containerd.

A **Job** as for conversions, or the owner's **host step**, would run in the containerd that it replaces, and need the core for
the way back. It would also need a privileged pod on each node, where the agent needs none.

## 1. The files of a release

| File | When it changes | Restart |
|---|---|---|
| `kubelet.service` | after the binaries | the kubelet; containers run on |
| `2k8s-kube-api.service` | after the binaries | `2k8s-kube-api`: some seconds without the API on the node |
| `2k8s-kube-api-failed.service` | after the binaries | none, `daemon-reload` only |
| `join.sh` and its files, new in `/opt/2k8s-edge/share` | after the binaries | none. So each node has a script for its reset, a converted one too |

**Order on a node**: containerd and runc, the kubelet, `2k8s-kube-api`, then the files. The files come last, as only the new
binary has them. **So a new `2k8s-kube-api` must start with the units of the release before it**: a rule for releases, with a
test that starts it with the last release's flags.

1. The new `2k8s-kube-api` runs with the old unit and is healthy: a request reaches the apiserver through it [v, as today].
2. It compares the files on the host with its own. Equal, or no unit among them: written, done.
3. Else it notes the step in its state, with the old units, sets the rollback timer with its own binary, writes the units, and
   restarts what changed. If the new unit does not start at all, also after a power cut, `2k8s-kube-api-failed.service` undoes it.
4. Healthy: the timer goes, and only now the node reports the new versions, so the upgrade waits for the files too.
5. Not healthy: the old files come back, then the old binaries, and the node reports `RolledBack`. The previous release needs no
   code for this: a switch that was rolled back is in its state file in a form that the first release reads [v, `resume` and `fail`].

A rollback of `2k8s-kube-api` later on, by an upgrade to the older release, puts that release's files back in the same way. Only a
release from before this change does not: it runs on with the newer units, so those must keep fitting it until no cluster has it.

**Drop-ins of the administrator** stay. A drop-in that repeats `ExecStart=`, as `docs/releases.md` tells for a mirror, hides the
new unit's flags: part 2 makes that one unnecessary, and the agent says in its condition if a unit has another one.

**Edited unit files** are overwritten, as by a join today. Changes belong into drop-ins. During a conversion the units stay as
they are, as its script watches them.

## 2. Settings and CAs

| On the host | From | Tried before | Restart |
|---|---|---|---|
| `HUB_URL` | `node-settings`, `hub-url` | the request for a tunnel there without the upgrade, with the hubs' CA | `2k8s-kube-api` |
| `POD_SIGNER` | `node-settings`, `pod-signer` | no | `2k8s-kube-api` |
| `RELEASES_URL` | `node-settings`, `releases-url` | no; a failed download says so | `2k8s-kube-api` |
| `hub-ca.crt` | ConfigMap `2k8s-hub-ca` | the same request | `2k8s-kube-api` |
| `cluster-ca.crt` | ConfigMap `kube-root-ca.crt`, kept by kube-controller-manager | a request to the apiserver with it, through the tunnel of now | `2k8s-kube-api` |
| `client-ca.crt` | `kube-system/extension-apiserver-authentication` | that the kubelet's certificate is one of it | `2k8s-kube-api`; the kubelet reads it again [v, its source] |

- **No second tunnel for the trial**: a hub closes a node's first tunnel for a second one [v, `addTunnel`], and with it each `exec` and
  watch, also when the trial then fails. A hub that would take the node answers the same request without the upgrade with 426 [v].
- Each is tried and applied by itself: a wrong mirror does not stop a new CA.
- `RELEASES_URL` is read from the environment, not from a flag in the unit: a release from before this would not start with
  the unit after a way back.
- The values replace those of the join in `node.env` and `/etc/2k8s-kube-api`. So a release that knows nothing of this
  starts with them too, and a new join replaces them.
- A key that is missing changes nothing. The CAs are always taken: a node that joined with others than the cluster has changes once.
- What fails the trial changes nothing, and is tried again in the next pass. What fails after the restart is taken back as in part 1, and
  tried again after 6 hours, then 12 and so on.
- **CAs must overlap.** First the ConfigMap has the old and the new one, then the servers change, and the old one goes when every
  node has the new. The node reports the hash of its settings and CAs in the annotation `edge.2you.io/settings`, to count them. A node
  that was offline all that time cannot come back by itself, and must join again.
- The hubs publish only their one CA, which they renew with the same key: no overlap is needed there. For another key the hubs
  would have to publish two; that is not part of this.
- For another `hub-url`, both addresses must work until every node has changed.
- The hubs can write only their own CA. They may create ConfigMaps, so a policy refuses them the others here, should one be missing.

## 3. containerd and runc

**What upstream says**

- An upgrade of containerd leaves containers running: its unit has `KillMode=process` [v, docs/ops.md and the unit].
- 1.7 to 2.3 is a supported direct step; otherwise one minor version at a time, or from one LTS to the next [v, RELEASES.md]. So 2.2 to 2.3 is one too. No way back is promised.
- A config of version 2 is migrated in memory at the start [v, docs/containerd-2.0.md].
- For Kubernetes 1.35 to 1.37 it recommends 2.3 [v]. So 2.3 LTS is what a cluster should name first.

**Where they go.** Into folders of their own, `/opt/2k8s-edge/containerd-<version>` and `runc-<version>`, with the links `containerd` and `runc`
to the current ones, as either can change alone. A drop-in of `containerd.service` puts both links first in `PATH`, and has containerd started from
its link, with the host's own arguments.

- The files of the distribution stay untouched: its package manager sees nothing, and an update of its package does not
  replace ours. Without the drop-in the host is as before. That is also the way back.
- The drop-in starts the host's own containerd if ours is not there. So a host whose `/opt/2k8s-edge` someone has deleted still has one.
  It also has the host's own command and `PATH` in comments, for the agent, `join.sh reset` and `convert.sh`.
- `PATH` names the link and not a version: a shim that runs on calls `runc` by that path for as long as its pod lives.
  A folder that is removed under it would leave pods that nobody can stop.
- containerd finds its shim through `PATH`, or beside its own binary [v, the source of 2.3.8].

**Before anything stops**, still with the old one at work, a node is refused with a reason if:
- containerd has containers of others, in another namespace than `k8s.io`;
- `containerd.service` is missing, or lacks `KillMode=process`: a restart would end every pod;
- the config names a `runc` or shim by its full path: ours would not be used;
- the new containerd cannot read the host's config, or makes another cgroup driver of it than the kubelet has;
- it is a step that upstream does not support, such as 1.7 to 2.4, or to an older minor version;
- the disk is too full: 256 MiB must be free beside a tenth of the file system, below which the kubelet evicts pods. Versions that nothing
  uses are removed first; after a change the node keeps that one and the one before it.

A refusal is final for that target, with the reason `Refused`. Then the old containerd gets the **pause image** that the new one names in its config:
the images it needs may be others than those of before, and offline nobody could get them later. If that fails, it is tried again, like a download.

**The applications are off**: the script requires `--drain` and `--evict-daemonsets`, so the node is drained and the pods of DaemonSets have left.
Containers would live through a restart. But pods that start in the old and end in the new major version are what others test
least. The network's DaemonSets, which tolerate the taint, run on through it.

**The switch**

1. All files are there and checked, containerd's as an archive of which only `containerd`, its shim and `ctr` are unpacked. It is upstream's dynamic one, which
   needs glibc 2.34 [v]. An older host is refused, as the new containerd cannot read the config there.
2. The state file has the previous version, or "the host's". Then the link and the drop-in, `daemon-reload`, a restart.
3. Healthy means more than an open socket, as a broken `runc` would pass that: through the CRI the agent starts and removes one
   sandbox with the host's network, which needs containerd, the shim, `runc` and the pause image, but no CNI. The version that answers and the `PATH` of the
   process must be ours too: something else, such as an `EnvironmentFile`, may set it.
4. Then the kubelet, and the rest as today: Ready, the taint goes, the DaemonSets must be Ready again.

**When the new containerd does not start**, or starts no sandbox in 5 minutes: the link goes back, containerd restarts, and the same
check runs again. The node reports `RolledBack` with the last lines of containerd's journal, and the script ends with `failed` and the reason. None of this
needs the core or a running containerd.

**The way back from 2.3 to 1.7** was the weak point, so it was tried first [v, a kind cluster in CI, 1.7.36 and 2.3.8]:

- 1.7 works with the database that 2.3 has migrated. A copy from before the switch gave nothing better, so none is kept.
- Pods that 1.7 had started live through both ways. **What 2.3 has started is started again** after the way back, as 1.7 finds a shim by the file `address`
  and 2.3 writes `bootstrap.json`. The node's condition says so.
- Each such pod leaves a **shim without a container**. For an hour after a change the agent ends those: only of the namespace `k8s.io`, only without a child
  process, whose sandbox does not run, and after a minute in which all this was so. First with SIGTERM, after 5 minutes with SIGKILL.
- **From 2.3 to 2.2 nothing is started again** [v, by hand with 2.3.8 and 2.2.2, without a kubelet]: the database, the version of the shims and that file are the same.
- That needs one thing more. containerd notes for each pod the path of its shim, `/opt/2k8s-edge/containerd/containerd-shim-runc-v2`, and gives the pod up if nothing is there
  when it starts [v, seen in CI and by hand]. So on the way back to the host's own the link stays, and leads to a directory `containerd-host` with a link to the host's shim.
  1.7 needs it too: without it, the pod's first process stays with its shim, and nobody ends the two [v].
- A rollback after a failed upgrade is the same way back: it restarts pods only from 2.x to 1.7, and only those that were started since the change.

**Downloads**: containerd's archive has 35 MB and runc 11 MB [v, 2.3.8 and 1.5.3 for amd64], beside 60 MB for a kubelet. On a slow
link that is more than one try of 15 minutes. Each finished file stays, so the next try goes on; `--node-timeout` must allow for it.
On the disk, two versions need about 180 MB.

**From where**: the releases of containerd and runc themselves. A mirror
(`releases-url`) must have all, as `<tag>/<file>` like the kubelet: `containerd-<version>/…`, `runc-<version>/runc-<version>-linux-<arch>`. The sums still come only
from `edge-artifacts`; `hack/runtime.sh` prints them, once it has checked containerd's attestation and runc's signatures.

### What can be used of the conversion

| Of `convert.sh` | Use |
|---|---|
| the check for containers of others | the same rule, in the agent |
| `drivers`: the cgroup driver as containerd itself sees it, from `config dump` | the same; tried with 1.7, 2.0 and 2.2 [v] |
| writing beside, `sync`, renaming; both states kept until the end | the agent does so already |
| the tests with a power cut at each command | the idea: an agent that ends at each of its writes |
| `with_driver`, which changes the config | not needed: we do not write the config |

The code itself stays in the script. It runs where no agent is.

**A revert to KubeEdge, and `join.sh reset`**, must take the drop-in away and start the host's containerd *before* they delete
`/opt/2k8s-edge`. Else the host has no containerd at all. This belongs to the first commit of part 3, not to a later one.

**A conversion** leaves containerd's version alone, as today. The next upgrade can name one. A conversion to a kubelet that needs a newer
containerd than the host has is refused before `edgecore` stops: `2k8s-kube-api check --for-kubelet` asks containerd what it has. A kubelet
since 1.26 needs CRI v1 (containerd 1.6), and one from 1.39 on the call `RuntimeConfig` (containerd 2.0) [v, sources of 1.32 to 1.38; for 1.39 what 1.38
announces, and each release so far has put it off by one more].

## Nodes that cannot do it yet

An older agent would ignore the new versions and report the target as reached in part. So the node reports what its agent can do, and
`upgrade-node.sh` refuses to give the others a containerd, with the reason. **The first use therefore takes two
upgrades**: one for `2k8s-kube-api`, one for containerd. Extra lines in the sums do no harm to older agents [v, `parseSums`].

## Offline, and a reboot half way

| When | What happens |
|---|---|
| offline before the start | the node is pending, as today |
| the link breaks during the downloads | nothing has changed yet; they go on later |
| the link breaks after them | the agent ends the switch by itself, or goes back. For files and settings "healthy" needs the apiserver, so a long break ends in a rollback: the safe side |
| power cut before the link is set | the old one starts; the agent begins again |
| power cut after it | the new one starts at boot. The agent finds the note in its state and undoes the switch, as for the kubelet today, then tries again; after three such breaks it gives up |
| the new containerd does not start at boot | the same: the agent needs no containerd to start [v, its unit] |
| power cut while files are written | each is written whole or not at all; the note says which set to restore |
| settings while offline | the node keeps what it has |

## Limits

- A unit that a later release drops stays on the host, and a changed `[Install]` section has no effect.
- A revert to KubeEdge from 2.x to a host's own 1.7 starts the pods again and leaves the shims without a container: no agent is there then.
- Only a conversion asks whether containerd is new enough for the kubelet. An upgrade to such a kubelet is rolled back after 5 minutes.
- A link that is gone for 5 minutes just after an upgrade takes that release back, as nothing shows that the units work.

## Security

| Who | Can | Kept by |
|---|---|---|
| a changed release or mirror | nothing: a node runs only what matches the cluster's sums | as today; the files are inside a binary with a sum |
| may write `node-settings` | send nodes to another hub: a loss of service, but no trust, as the CAs are elsewhere | the cluster's RBAC |
| **the hub, taken over** | not give nodes a client CA or cluster CA of its own | nodes read these two from where Kubernetes itself publishes them, never from a copy by the hub |
| an edge node | read public certificates and settings, no more than its files have today | one Role with names |

The third row matters most: with a client CA of its own, the hub would be root on every edge node through the kubelets. The hub may
create ConfigMaps in `2k8s-edge` and `kube-system` [v, `deploy/hub/rbac.yaml`], so the policy `2k8s-hub-node-inputs` refuses it those
that nodes take. It has no right to change one that is there.

## Rejected

- **Files as an artefact of their own**: one more download and sum, and a pair that can be mixed up.
- **Packages of the distribution** for containerd: other versions on each system, no sums from the cluster, no way back.
- **containerd over the host's files** in `/usr/bin`: the package manager would put its own back at any time.
- **Always the containerd that fits the release**: hosts have their own, and their owners may want to keep it.
- **`node.env` as a whole from the cluster**: half of it belongs to the node.
