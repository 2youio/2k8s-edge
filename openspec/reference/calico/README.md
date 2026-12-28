# Calico on edge nodes: use cases

Every case in which Calico needs something of 2k8s-edge, and the spec that has it. This page is an index: the specs count.
Checked against the source of Calico v3.33 and, where the table says so, in `tests/cluster/run.sh --with calico`, which CI runs.
Calico is optional: 2k8s-edge works without it ([`any-cluster`](../../specs/2k8s-edge/any-cluster/spec.md)).

[offline]: ../../specs/2k8s-edge/disconnected-operation/spec.md
[writes]: ../../specs/2k8s-edge/offline-writes/spec.md
[local]: ../../changes/2k8s-kube-api-local-writes/specs/2k8s-edge/local-writes/spec.md

## A node starts again during an outage

calico-node and the CNI plugin do more with the API when they start than when they run. All of these are needed together.

| # | Calico | Without the core | Spec | State |
|---|---|---|---|---|
| 1 | calico-node reads its Node, pools, policies and configuration | the cache answers, for each identity what it has read before | [`kube-api-cache`](../../specs/2k8s-edge/kube-api-cache/spec.md), [`disconnected-operation`: Pods keep API reads][offline] | built, tested |
| 2 | it looks for `kubeadm-config`, Rancher's `full-cluster-state` and KubeVirt's migrations, which most clusters do not have | the apiserver's `404` is repeated | [`disconnected-operation`: Why a 404 is repeated][offline] | built, tested |
| 3 | it creates its Tiers without asking whether they exist | `409`, as online | [`disconnected-operation`: Why a create is answered with 409][offline] | built, tested |
| 4 | the CNI plugin writes a pod's address and container ID to the pod's annotations | answered as done with the preset `calico`, not delivered | [`offline-writes`: The calico preset][writes] | built, tested |
| 5 | calico-node writes the node's addresses and interfaces to the Node's annotations | the same; calico-node writes them again after the reconnect | [`offline-writes`: The calico preset][writes] | built, tested |
| 6 | Felix writes a new WireGuard key | `503`, so that Felix repeats it until the core has it. Encrypted traffic with other nodes waits for that | [`offline-writes`: Why not all writes are answered as done][writes] | built |
| 7 | pods with `host-local` get addresses of the node's podCIDR | needs no write | [`disconnected-operation`: A node restarts without the core][offline] | built, tested |
| 8 | pods with `calico-ipam` get addresses of the node's block, by writes to the API | kept on the node, shown and delivered later, with the preset `calico-ipam` | [`local-writes`][local], [design](../../changes/2k8s-kube-api-local-writes/design.md) | **not built**. Today no new sandbox starts offline |
| 9 | calico-node and the CNI plugin need a token | the kubelet mounts the last one again; its default lifetime is a year. Calico's own `install-cni` and token refresher ask for one of 24 hours instead, which nobody can give or renew offline: see the setup | [`disconnected-operation`: The kubelet gets the last issued token offline][offline] | built, tested with the setup below |

## While connected, and in the cluster

| # | Calico | 2k8s-edge | Spec or doc | State |
|---|---|---|---|---|
| 10 | its clients read custom resources, which exist as JSON only | the cache serves them as any other | [`kube-api-cache`: JSON and protobuf](../../specs/2k8s-edge/kube-api-cache/spec.md) | built |
| 11 | enabled `IPPool`s are Calico's to give addresses from | `2k8s-hub` gives no podCIDRs from a `Site` range that overlaps one, and says so. A disabled pool may cover the range, for Calico to route it | [`node-lifecycle`: Pod CIDRs come from the node's site](../../specs/2k8s-edge/node-lifecycle/spec.md) | built |
| 12 | pods with addresses outside of the podCIDR, as from a pool, use `kubernetes.default` | the node knows them by its routes | [`pod-access`: Pods reach the API as kubernetes.default](../../specs/2k8s-edge/pod-access/spec.md) | built |
| 13 | the same pods are called by the apiserver, as webhooks are | not reached through the hub, which knows edge pods by podCIDR | [`pod-access`: The apiserver reaches pods on edge nodes](../../specs/2k8s-edge/pod-access/spec.md) | not possible |
| 14 | Calico on core nodes | does not mind edge nodes that it does not run on. 2k8s-edge makes no routes between pods of core and edge | [`docs/requirements.md`](../../../docs/requirements.md) | |

## Which IPAM

| | `host-local` on the podCIDR | `calico-ipam` |
|---|---|---|
| New sandboxes offline | yes | only with S16, not built |
| Addresses from | the `Site`'s range, or kube-controller-manager's | Calico's pools, which can be per site by `nodeSelector` |
| Addresses per node | the podCIDR | one block; `blockSize: 25` recommended, 128 addresses for 110 pods |
| Needs of the rest of the cluster | nothing | strict affinity and one block per node, core nodes too |
| The apiserver reaches edge pods (`pod-ranges`) | yes | no |
| `calicoctl ipam`, reservations, fixed addresses by annotation | no | yes |
| If the Node is deleted during an outage | the podCIDR may go to another node | the block may |

**Use `host-local`,** unless edge pods must have addresses of Calico's pools.

## Setup with host-local

An example is `tests/cluster/calico.yaml`; its token has a lifetime of its own, for the test only.

1. A DaemonSet of calico-node for edge nodes, apart from the core's, with `KUBERNETES_SERVICE_HOST=127.0.0.1` and `KUBERNETES_SERVICE_PORT=10550`,
   the CA of `2k8s-kube-api`, `USE_POD_CIDR=true`, and no Typha: calico-node must read the Tiers through the node's cache itself.
2. `CALICO_MANAGE_CNI=false`, and `install-cni` without a ServiceAccount token, or it stops when it cannot ask for one offline. Write
   `calico-kubeconfig` yourself, with a `tokenFile` that is a copy of the pod's token, kept current. Leave that token its default lifetime (`expirationSeconds: 3607`).
3. In the CNI config `"ipam": {"type": "host-local", "subnet": "usePodCidr"}`.
4. The preset `calico` for all nodes, before the first outage: [`deploy/node/README.md`](../../../deploy/node/README.md#calico-and-others-that-write-when-they-start).
5. Each node must have started calico-node and a pod once while connected.

The setup with `calico-ipam` is in [`local-writes`][local].
