# Design

Marks: [v] checked, with how; [i] inferred; [?] to check.

## P1 — An explicit setting

A node without a podCIDR looks the same whether it needs none or kube-controller-manager will give it one in a moment [v: `wantsPodCIDR`].
Taking the taint off in the second case would let pods start before their CNI has a range. So the operator says it.

Rejected: seeing it in the preset `calico-ipam`. `2k8s-hub` would have to know a preset by its name, and presets are the operator's.

## P2 — For the whole cluster, `Site` ranges too

With `none` a `Site`'s `podCIDR` is ignored, not used where there is one: it cannot be changed or unset once set [v: CRD], so one that overlaps an
`IPPool` made later would keep new nodes of that site out for good. The Site's status then has no allocations, no count of free blocks and neither of the
conditions `PodCIDRRangeFull` and `PodCIDRRangeConflict`; those from before are removed.

A cluster with `host-local` on some edge nodes and `calico-ipam` on others keeps `hub`.

## P3 — The taint stays in `join.sh`

The hub removes it, as today, so a node needs no setting of its own and the hub's can change at any time. With `none` that is one patch, without a look at Sites or pools.

## P4 — What else reads a node's podCIDR

| Reader | Without one |
|---|---|
| kube-proxy with `detectLocalMode: NodeCIDR`, as in `2k8s-edge-daemonsets.yaml` | waits 5 minutes, then exits [v: source of 1.34.13 and 1.37.0, `pkg/proxy/node.go`]. Needs another mode, below |
| The CNI config of `2k8s-edge-daemonsets.yaml`, and `host-local` with `usePodCidr` | cannot work: they need `hub`, or kube-controller-manager |
| `2k8s-kube-api`, to tell its pods from others at `kubernetes.default` | knows them by the node's routes [v: `allowed` in `internal/kubeapi/podaccess/listener.go`]. But it takes its facts as incomplete and reads them again each second instead of each minute [v: `facts.go`]. So a node without the taint counts as complete. If it gets a podCIDR later, that is seen within a minute; until then pods without a route of their own, as behind a bridge, can be refused |
| `2k8s-hub`, for `pod-ranges` | does not reach the node's pods. The same as with `calico-ipam` and a podCIDR: their addresses are not in it |
| `node.sh`, for a node that changes its agent | carries no podCIDR; nothing to change [i] |
| The kubelet with containerd | does not need it [i] |

**kube-proxy.** With `calico-ipam`, `NodeCIDR` is wrong even where there is a podCIDR: the pods' addresses are not in it, so kube-proxy takes their traffic
to Services for traffic from outside [i: not tried]. `detectLocalMode: InterfaceNamePrefix` with `detectLocal.interfaceNamePrefix: cali` goes by Calico's interfaces and needs no
range [v: in kube-proxy's source, and with Calico on an edge node, task 1.1]. The release's manifest keeps `NodeCIDR`: it goes with the release's CNI config.

## P5 — Changing the setting

- **`hub` to `none`:** nodes keep the podCIDRs they have, as Kubernetes does not let them change. Nodes that wait with the taint get rid of it.
- **`none` to `hub`:** nodes without a podCIDR get one, as new ones do; kube-proxy with `NodeCIDR` restarts when it sees it [v: source].
- **kube-controller-manager with `--allocate-node-cidrs`** may run beside `none`: the hub no longer competes with it. But it still does not start while a node has a
  podCIDR outside of its `--cluster-cidr`, so where the hub has given some, it stays off.
