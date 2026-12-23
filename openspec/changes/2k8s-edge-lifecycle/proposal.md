# Proposal

> **Changed 2026-12-23:** the CRD `EdgeNodeUpgrade` and its controller are given up for a script that upgrades one node. The node agent, `Site`, the podCIDRs and the settings stay. [`2k8s-edge-node-scripts`](../2k8s-edge-node-scripts/proposal.md) replaces it. What
> follows describes the code as it is until then.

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
  - **CRD `EdgeNodeUpgrade`** (`edge.2you.io/v1alpha1`, cluster-scoped): the target versions of
    kubelet and `2k8s-kube-api` (from the build), the node groups as label selectors, a drain
    timeout and how many nodes may be upgraded at once per group. Its status holds counts and the nodes that failed, not a row per
    node (D8).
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
- **The upgrade controller in 2k8s-hub** walks an `EdgeNodeUpgrade`. For each node it cordons
  and drains the node, then sets the annotation `edge.2you.io/target-version`. When the node
  reports done, it uncordons the node. On failure it stops that group.
- **The node agent** downloads the versions it is told to use, from GitHub
  releases (D15). It checks them against the build's digests, replaces the binaries, restarts kubelet or itself,
  and reports in the Node condition `EdgeSoftwareCurrent` and the annotation
  `edge.2you.io/version`. A failed start rolls back to the previous binaries.
- **Config changes** in `2k8s-edge/kubelet-config` or the Node's labels are applied by the agent
  without a version change.
- **Installers and pipelines** upgrade edge software by applying an `EdgeNodeUpgrade` and reading its status.
- **Status** comes from Node conditions, the `Site` status and `EdgeNodeUpgrade` status, all
  readable with kubectl.
- **Applications off the node, if asked for** (`evictApplications`): work that restarts containers takes the pods of
  DaemonSets off as well, with the taint `edge.2you.io/maintenance`, and waits until they are back.

### Rules of an upgrade (R15)

| Case | What happens |
|---|---|
| Groups | in parallel, `concurrency` nodes at a time inside each, 1 unless set; the first failure stops its group |
| Nodes no selector picks | a last group. Overlapping selectors: the first wins |
| An invalid or repeated selector; another active upgrade of the same nodes | condition `Invalid`, no node is touched |
| `spec.nodes` | only those nodes, split by the groups |
| Drain | before a Ready node, limited by `drainTimeout`; a pod no controller owns fails the node |
| Cordon | the upgrade's own is marked by `2you.io/upgrade-cordon`; an operator's cordon stays |
| A not-Ready node with a tunnel | upgraded without a drain, which repairs a stuck kubelet: the agent runs apart from it |
| A node with no tunnel | in `status.pending`; upgraded when it is back. 2k8s-edge has no other way to it |
| Success | the label `2you.io/version` is the build; the hub sets it, as a node may not set it itself |
| `spec.stop: true` | no node starts; the node in progress ends and is uncordoned |

Whoever drives an upgrade waits for `Complete` **or** `Invalid`, and reads `status.failed` and `status.pending`. `Complete` can be
true with nodes still pending. To give up on a timeout or a cancel, set `spec.stop`.

### The CRDs

The schema is in `deploy/crds`. Examples:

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

```yaml
apiVersion: edge.2you.io/v1alpha1
kind: EdgeNodeUpgrade
metadata:
  name: build-2027-01
spec:
  build: "2027.01"            # the key in edge-artifacts, and the label 2you.io/version
  versions:
    kubelet: v1.34.2
    kubeApi: 0.9.0            # 2k8s-kube-api
  groups:                     # in parallel; concurrency nodes at a time inside each
  - selector: topology.2you.io/site=plant-a   # as in kubectl
  - selector: upgrade-wave in (2,3)
    concurrency: 5
  nodes: []                   # empty: all 2k8s-edge nodes
  drainTimeout: 10m
  nodeTimeout: 20m
  evictApplications: false
  stop: false
  # mode: Convert and Revert are S9's
status:
  conditions: []              # Invalid, Complete
  nodes: 42
  upgraded: 40
  pending: [edge-0031]        # no tunnel
  failed:                     # counts and failures, not one row per node
  - {node: edge-0012, reason: "pod default/debug has no controller"}
```

## Capabilities

### New Capabilities

- `2k8s-edge/node-lifecycle`: how edge software and settings are changed through the Kubernetes
  API, and what reports their state.

### Modified Capabilities

None.

## Impact

- `api/`, `internal/controller`: CRD types and generated clients; the upgrade, `Site` and podCIDR controllers in
  2k8s-hub; `internal/agent`: the agent part of `2k8s-kube-api`.
- 2k8s-hub's RBAC (`deploy/hub/rbac.yaml`): cordon, drain (list Pods, evictions), patch Node
  annotations and conditions, the two CRDs, list Calico IPPools, events, and the controllers' Lease.
- Releases of `2youio/2k8s-edge` with `2k8s-kube-api` and the upstream kubelet for amd64 and arm64,
  and the image `ghcr.io/2youio/2k8s-hub` (D15). `docs/releases.md`.
- ConfigMap `2k8s-edge/edge-artifacts` with the build's SHA-256 sums, written by the cluster's administrator or installer; the
  nodes' Role lets the agent read it.
- Edge firewalls: HTTPS to GitHub's release downloads, beside `ghcr.io`.
