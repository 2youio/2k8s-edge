# Proposal

Stage S17 of `openspec/reference/2k8s-edge/README.md` (R7, R14; decision D7). Needs S8 and S16.

## Why

With `calico-ipam` pods take their addresses from Calico's blocks, and nothing on the node needs `spec.podCIDR`. Yet a new node keeps the
taint `edge.2you.io/pod-cidr-pending` until it has one. So where kube-controller-manager gives none, an operator must find a
range for `--default-pod-cidr` that overlaps nothing, for addresses that no pod will have.

## What Changes

- **A flag of `2k8s-hub`, `--pod-cidrs`:** `hub`, the default, is as today. With `none` the hub gives no podCIDRs and takes the taint off
  new nodes at once.
- With `none` the `podCIDR` of a `Site` is not used, and its status has nothing about it.
- `none` together with `--default-pod-cidr` is refused at the start.
- The docs say how to run `calico-ipam` without podCIDRs, and what kube-proxy needs then.

## Not in this change

A range that the hub chooses itself for `host-local`. It cannot see the networks at the sites, so its choice could be one of theirs.

## Capabilities

### Modified Capabilities

- `2k8s-edge/node-lifecycle`: podCIDRs come from the node's site, unless this is off.
- `2k8s-edge/node-join`: a node needs a podCIDR only where its CNI does.

## Impact

- `cmd/2k8s-hub`, `internal/controller/leader`, `internal/controller/podcidr`, a small change in `internal/kubeapi/podaccess`, docs, the
  cluster test `calico-ipam`. No new rights, no change on nodes, `join.sh` and `node.sh` stay as they are.
- Nothing changes without the flag. An older hub does not know it and does not start with it: upgrade first, then set it.
