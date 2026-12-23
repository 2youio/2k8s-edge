# Proposal

> **Changed 2026-12-23:** the CRD `EdgeNodeUpgrade` and its controller were built and are gone again. What is left here is the node agent, `Site`, the
> podCIDRs and the settings; a script upgrades one node ([`2k8s-edge-node-scripts`](../archive/2026-12-23-2k8s-edge-node-scripts/proposal.md)).

Stage S8 of `openspec/reference/2k8s-edge/README.md` (decisions D10, D12). Needs S2; S9 uses it.

## Why

2k8s-edge is to be managed through the Kubernetes control plane only (D12): no node tool, no API of its
own, no ssh after the first join. After S2, the kubelet's config and the versions of kubelet and
`2k8s-kube-api` are still files that `join.sh` wrote once.

## What Changes

- **Host access once.** `join.sh` only bootstraps (containerd is there already): the first kubelet and
  `2k8s-kube-api` binaries, the bootstrap token, the hub CA. Everything after that is driven from
  Kubernetes objects.
- **`2k8s-kube-api` is the node agent.** It already runs as root under systemd on every edge node
  and survives kubelet restarts; it applies the node's software and config. No extra DaemonSet or
  binary is needed on the node.
- **Desired state in Kubernetes objects:**
  - **The annotation `edge.2you.io/target-version`** of a Node: the build and the versions of kubelet and `2k8s-kube-api` that the node is to run.
  - **CRD `Site`** (`edge.2you.io/v1alpha1`, cluster-scoped, named as the `topology.2you.io/site`
    value): autonomy seconds, site-local on or off, and the site's pod CIDR range, with a status of
    nodes, Ready nodes and connected tunnels. 2k8s-hub copies its values onto its nodes as
    annotations (`edge.2you.io/autonomy-seconds`, `edge.2you.io/site-local`), which is what the
    edge reads (D10); a node label of the same name overrides it.
  - **ConfigMap `2k8s-edge/kubelet-config`**: the `KubeletConfiguration` every 2k8s-edge node runs,
    with per-node values (cluster DNS, node IP) taken from the Node's labels.
- **PodCIDRs from the site**: 2k8s-hub sets each new 2k8s-edge node's `spec.podCIDR` from its
  `Site`'s range (a /26 by default), or from `--default-pod-cidr` for a node in no site or in one without a range, before
  the kubelet starts pods (D7). It records allocations in the `Site` status.
- **The node agent** downloads the versions it is told to use, from GitHub
  releases (D15). It checks them against the build's digests, replaces the binaries, restarts kubelet or itself,
  and reports in the Node condition `EdgeSoftwareCurrent` and the annotation
  `edge.2you.io/version`. A failed start rolls back to the previous binaries.
- **Config changes** in `2k8s-edge/kubelet-config` or the Node's labels are applied by the agent
  without a version change.
- **Status** comes from Node conditions and the `Site` status, readable with kubectl.

### The CRD

The schema is in `deploy/crds`. An example:

```yaml
apiVersion: edge.2you.io/v1alpha1
kind: Site
metadata:
  name: plant-a               # the topology.2you.io/site value
spec:
  autonomySeconds: 86400      # optional limit to how long pods stay through a disconnect; none by default
  siteLocal: true             # filter endpoints to this site's nodes
  podCIDR: 10.200.0.0/20      # each node gets a /26 from here by default
status:
  nodes: 42
  readyNodes: 41
  connectedTunnels: 41
  podCIDRsFree: 22
  podCIDRAllocations: [...]   # which ranges are given to which nodes
```

## Capabilities

### New Capabilities

- `2k8s-edge/node-lifecycle`: how edge software and settings are changed through the Kubernetes
  API, and what reports their state.

### Modified Capabilities

None.

## Impact

- `api/`, `internal/controller`: the CRD type and its generated client; the `Site` and podCIDR controllers in
  2k8s-hub; `internal/agent`: the agent part of `2k8s-kube-api`.
- 2k8s-hub's RBAC (`deploy/hub/rbac.yaml`): patch Node annotations and
  conditions, the CRD, list Calico IPPools, events, and the controllers' Lease.
- Releases of `2youio/2k8s-edge` with `2k8s-kube-api` and the upstream kubelet for amd64 and arm64,
  and the image `ghcr.io/2youio/2k8s-hub` (D15). `docs/releases.md`.
- ConfigMap `2k8s-edge/edge-artifacts` with the build's SHA-256 sums, written by the cluster's administrator or installer; the
  nodes' Role lets the agent read it.
- Edge firewalls: HTTPS to GitHub's release downloads, beside `ghcr.io`.
