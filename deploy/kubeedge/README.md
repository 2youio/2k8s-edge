# Converting the nodes of KubeEdge

Two scripts switch one node from KubeEdge's `edgecore` to the upstream kubelet and `2k8s-kube-api`, or back: `convert.sh` on the
host, and `node.sh` with kubectl for its Node. The node keeps its name, labels, taints and site; its pods are made again, and it
may get another podCIDR. Which nodes, and when to stop, is up to you.

## The cluster, once

1. Install 2k8s-edge ([install.md](../../docs/install.md)) beside KubeEdge, and `2k8s-edge-kubeedge.yaml`: it lets `2k8s-hub`
   keep [sites and NodeGroups](#sites) in step.
2. Put the build into the ConfigMap `edge-artifacts` ([releases.md](../../docs/releases.md)).
3. Select the nodes of each DaemonSet that is for one kind only by the label `capability.2you.io/edge-agent`: nodes of 2k8s-edge have it with the
   value `2k8s-edge`, those of KubeEdge do not. A DaemonSet that a node needs for its network must tolerate the taint of step 2 below.

## One node

`convert.sh` needs the files of `node/`, in `../node` as in `2k8s-edge-deploy-<version>.tar.gz`, or in its own directory. The
[package](../node/README.md#with-the-package) has all of them: there it is `2k8s-edge-node convert`. Its values are in a file:

```
NODE_NAME=edge-0001
HUB_URL=wss://edge.example.com:10443/tunnel
HUB_CA=hub-ca.crt
CLUSTER_CA=cluster-ca.crt
CLIENT_CA=client-ca.crt
KUBE_API=2k8s-kube-api
KUBELET_VERSION=v1.34.2
SUMS=sums
```

They are those of [join.sh](../node/README.md), with paths relative to the file. `NODE_NAME` must be the name that the host has as a node of KubeEdge. And:

| Key | |
|---|---|
| `SUMS` | required: the sums of the build, as in `edge-artifacts`. Both binaries must be in it |
| `KUBE_API` | the binary, of the same release as `convert.sh`; not needed with the package, which has it |
| `KUBELET` or `KUBELET_VERSION` | the binary, or the version to download, from `RELEASES_URL` if that is set |
| `KUBELET_CONFIG` | the ConfigMap `kubelet-config`, if yours is another than that of the release |

`NODE_LABELS` and `NODE_TAINTS` have no effect on a Node that is there: give them to `node.sh`. The bootstrap token, [one for each
node](../../docs/install.md#4-the-first-edge-node), comes on stdin, and is deleted from the host at every end.

```sh
# 1. On the host, as root, while edgecore runs. This changes nothing that runs.
./convert.sh check 2k8s-edge -f values <token

# 2. With kubectl: all pods off, those of DaemonSets too. Any NoExecute taint of yours will do. Wait until they have left.
kubectl cordon edge-0001
kubectl drain edge-0001 --ignore-daemonsets --delete-emptydir-data
kubectl taint node edge-0001 example.com/maintenance=:NoExecute
./node.sh renew --node edge-0001 --copy 2k8s-edge/renew-edge-0001 # only for another podCIDR, see below

# 3. On the host. It returns at once with 4, and the switch goes on without the shell.
./convert.sh start 2k8s-edge -f values --id convert-1 --until $(($(date +%s) + 1200)) <token

# 4. With kubectl, as soon as "convert.sh status" has another phase than "prepare".
./node.sh 2k8s-edge --node edge-0001

# 5. On the host, until it ends with another code than 4.
./convert.sh status --wait 60

# 6. With kubectl. If 5 ended with 3, first: ./node.sh kubeedge --node edge-0001
# Wait first until the pod of your CNI on the node is Ready: until then, new pods may get addresses of the network it had with KubeEdge.
kubectl taint node edge-0001 example.com/maintenance:NoExecute-
kubectl uncordon edge-0001

# 7. With kubectl: the label with the build, and your host step, if you have one.
./upgrade-node.sh --node edge-0001 --build 2027.01 --kubelet v1.34.2 --kube-api 26.12.0
```

**The switch does not end without step 4**: the host waits for it, and goes back 5 minutes before `--until`. It may come after the new kubelet has
started, but until then the node has the DaemonSets of KubeEdge's nodes, and no exec or logs: `2k8s-hub` gives it no serving certificate.

**The way back** is the same with `kubeedge` in place of `2k8s-edge` in 1, 3 and 4, without a token, values, step 7 and `renew`, while `cloudcore`
is there. With a `2k8s-kube-api` of 26.12.0-rc0 on the host it does not wait for step 4, which works afterwards too. If it fails, the host stays with 2k8s-edge: `node.sh 2k8s-edge` then, with the same `--labels` and `--taints` as before.

### `convert.sh`

The switch downloads the binaries, checks their sums, tries the hub with the token, and refuses a containerd that is too old for the
new kubelet, all while `edgecore` still runs. Then it stops the
old side, starts the new one and waits until the node is `Ready`. If that fails, or the host reboots half way, the host runs
the side of before again. `--until`, in seconds since 1970, is the end of all this and has 5 minutes for the way back in it: give a slow link more.
`check` keeps the kubelet that it has downloaded, for `start`.

`status` tells how the last switch stands, after a reboot too. `start` with the `--id` of the last switch does the same and starts nothing: to try
again, take a new one.

On stdout there are only lines `key=value`; ignore keys that you do not know.

| Key | |
|---|---|
| `side` | what the host runs: `kubeedge`, `2k8s-edge` or `none` |
| `state` | `checked`, `running`, `done`, `refused`, `failed`, `none` if there was no switch, or `unknown` |
| `phase` | while it runs: `prepare`, `stopped`, `join`, `ready`, `settle`, or `back` on the way back after a failure |
| `to`, `id`, `reason` | of the last switch |

| Exit code | |
|---|---|
| 0 | done, or it was so already; or the check found nothing |
| 1 | anything else, such as a host that has switched but whose kubelet does not run on: see `side` and `reason` |
| 2 | refused, nothing was changed |
| 3 | failed, and the host runs the side of before |
| 4 | still at work |

### `node.sh`

```
node.sh renew     --node <name> --copy <namespace>/<ConfigMap> [--timeout 10m]
node.sh 2k8s-edge --node <name> [--labels <a=b,...>] [--taints <a=b:NoSchedule,...>]
node.sh kubeedge  --node <name>
```

Its exit codes and output are those of [`upgrade-node.sh`](../../docs/releases.md#upgrading-a-node); it has no 3. Each command can be stopped at any point and run
again, on another machine too.

- **`2k8s-edge`** sets the labels and taints of a 2k8s-edge node, and yours. Labels that the node has already stay as they are. Without `--taints` it is
  `node-role.kubernetes.io/edge:NoSchedule`, as for a node that joins. It refuses a Node that is not KubeEdge's: one with neither the version of its
  kubelet nor both labels that this sets, `node-role.kubernetes.io/edge` and `node-role.kubernetes.io/agent`, or one that has joined as a 2k8s-edge node.
- **`kubeedge`** takes off again what `2k8s-edge` has set, and what only a 2k8s-edge node has. A label that you have changed since stays. While the Node
  does not have the version of KubeEdge's kubelet yet, the label `edge.2you.io.node-restriction.kubernetes.io/conversion` is `kubeedge`, so that `2k8s-edge` works after a failure.

It needs the rights to get and patch `nodes`, `nodes/status` for `kubeedge`; and for `renew` to create and delete `nodes`, get `clusterobjectsyncs`, list `pods` in all
namespaces, and all for the ConfigMap.

## podCIDRs

With `--pod-cidrs=none` of `2k8s-hub`, leave out `renew`: nodes need no podCIDR.

Otherwise a converted node needs one of its `Site`'s range, or of `--default-pod-cidr`. That
of a KubeEdge node is often from kube-controller-manager, and nobody can change the podCIDR of a Node. `node.sh renew` puts a new
Node without one in the place of the old, with all else that it had, and `2k8s-hub` gives it one after step 4.

- Use it only when kube-controller-manager runs with `--allocate-node-cidrs=false`. With podCIDRs outside of its
  `--cluster-cidr` it **does not start again** otherwise.
- The node must be drained, and `edgecore` and `cloudcore` must run: `cloudcore` has to forget the old Node before there is a new one. If its
  `ClusterObjectSync` `<node>.<UID of the old Node>` stays, delete that.
- **While `renew` has not ended with 0, only the ConfigMap of `--copy` has the Node.** Run it again until it has.
- The Node has another UID. Kubernetes makes the Lease and the CSINode again; other objects that a Node owns are
  deleted, and their controllers must make them again.
- A Node that got no other podCIDR gets the old one back with `node.sh kubeedge`; else it keeps the new one. KubeEdge does not use it, but a CNI may.

## Sites

KubeEdge knows a site as a `NodeGroup`, 2k8s-edge by the labels `topology.2you.io/site` and
`topology.kubernetes.io/zone`. While the cluster has a KubeEdge node, `2k8s-hub` keeps them the same: whichever
of the two you change, the other follows; if both changed, the site's label wins. Nodes of both kinds are in the
group, so all of a site see the same endpoints, with these limits: `cloudcore` filters only those of a Service with
the annotation `apps.kubeedge.io/service-topology: range-nodegroup`, and v1.23.1 its `EndpointSlice`s only once a node has asked
for a custom resource; on a node of 2k8s-edge the `EndpointSlice`s have the whole site, the older `Endpoints` only the node's own.
`topologyEnabled` is set in every group with a site. A group that is
deleted while nodes are in its site is made again: take the label off the nodes. A node chosen by a group's
`matchLabels` cannot be moved by its site label; an event says so.

If a KubeEdge node changes its zone, restart its pods: `2k8s-hub` has the zones of endpoints corrected only for 2k8s-edge nodes.

Do not convert a node whose zone is not that of its site yet: its pods would see the wrong endpoints.

**Make the `Site` first.** A converted node waits for it as a new one does, with the taint `edge.2you.io/pod-cidr-pending`: `2k8s-hub` makes no `Site` for a
`NodeGroup` or a label. If the hub [makes the pools of sites](../../docs/install.md#a-calico-ippool-for-each-site), give the `Site` the `podCIDR` and the `nodeCIDRMaskSize`
of the pool that the KubeEdge nodes of the site use: the hub takes that one over, and `kubectl wait --for=condition=Ready site/<name>` says when.

## When KubeEdge can go

When no node runs it, and none may have to go back:

```sh
kubectl get nodes -o wide | grep -e -kubeedge-
```

From then on `2k8s-hub` leaves the `NodeGroup`s alone. Then delete `2k8s-edge-kubeedge.yaml`.

## Limits

- Every new `cloudcore` pod takes the next port from 10351 on, kept in ConfigMap `kubeedge/tunnelport`, and its iptables
  rules lead that port to it on the control plane's hosts. After about a hundred of them it would be one of `2k8s-hub`'s:
  10443 to 10450. Look at the ConfigMap before you install `2k8s-edge`, and now and then while KubeEdge is there.
- The host needs systemd, containerd as `containerd.service`, and 600 MiB free in `/var/lib`.
- A kubelet needs containerd 1.6 or later, and from 1.39 on 2.0, by what 1.38 announces. The conversion does not bring another
  containerd: install one first, or convert to an older kubelet, and [upgrade both](../../docs/releases.md) then.
- With `cgroupDriver` in the kubelet's config, containerd must have the same. If it has not, the switch changes
  `SystemdCgroup` in its config and restarts it, and the way back or a failure gives the old config back. A host is
  refused, before anything is changed there, when containerd has containers of others too, such as Docker's, or when
  the setting is in an imported file or in a config of version 1. What you change in the config later stays
  after the way back.
- The way back gives the host its own containerd back, if an upgrade had given it another. If that goes back from 2.x
  to 1.7, containers that 2.x had started are started again. With a 2.x of the host's own that happens
  only when containerd next restarts after the way back.
- `/var/lib/2k8s-edge-convert` on the host keeps `edgecore`'s binary, unit, config and certificates for the way back, and
  containerd's config. Files that its config names elsewhere are not saved. When no way back is wanted any more,
  delete `saved` in it, and nothing else: the rest says which kubelet may start.
- The way back works as long as the certificate of `edgecore` is valid; nothing renews it meanwhile. `check kubeedge` looks, if the host has `openssl`.
- After a reboot in the middle of a conversion, parts of the new node stay on the host until the next switch. None of them runs.
- If 2k8s-edge's own DaemonSets run on KubeEdge's nodes too, but did not yet when a node was converted, delete their
  pods on that node after the way back.
- A Node that is deleted and joins again after its conversion is an ordinary 2k8s-edge node: it has no way back.
