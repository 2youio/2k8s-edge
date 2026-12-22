# Proposal

Stage S8 of `openspec/reference/2k8s-edge/README.md` (decisions D10, D12). Needs S2; S9 uses it.

## Why

2k8s-edge is to be managed through the Kubernetes control plane only (D12): no node tool like
keadm, no API of its own, no ssh after the first join. KubeEdge needed keadm on each host,
host-side `edgecore.yaml` edits, and installer reruns over ssh for upgrades, and
`edge-node/kubectl-managed` lists the settings that still live on the host as exceptions. After
S2, kubelet's config and the versions of kubelet and `2k8s-kube-api` are still files the installer
wrote once.

## What Changes

- **Host access once.** The node installer only bootstraps: containerd, the first kubelet and
  `2k8s-kube-api` binaries, the bootstrap token, the hub CA. Everything after that is driven from
  Kubernetes objects.
- **`2k8s-kube-api` is the node agent.** It already runs as root under systemd on every edge node
  and survives kubelet restarts; it applies the node's software and config. No extra DaemonSet or
  binary is needed on the node.
- **Desired state in Kubernetes objects:**
  - **CRD `EdgeNodeUpgrade`** (`edge.2you.io/v1alpha1`, cluster-scoped): the target versions of
    kubelet and `2k8s-kube-api` (from the build), the node groups as label selectors, a drain
    timeout and how many nodes may be upgraded at once per group. It follows the groups model of
    `edge-node/node-upgrade`. Its status holds counts and the nodes that failed, not a row per
    node (D8).
  - **CRD `Site`** (`edge.2you.io/v1alpha1`, cluster-scoped, named as the `topology.2you.io/site`
    value): autonomy seconds, site-local on or off, and the site's pod CIDR range for the site, with a status of
    nodes, Ready nodes and connected tunnels. 2k8s-hub copies its values onto its nodes as
    annotations (`edge.2you.io/autonomy-seconds`, `edge.2you.io/site-local`), which is what the
    edge reads (D10); a node label of the same name overrides it.
  - **ConfigMap `2k8s-edge/kubelet-config`**: the `KubeletConfiguration` every 2k8s-edge node runs,
    with per-node values (cluster DNS, node IP) taken from the Node's labels.
- **PodCIDRs from the site**: 2k8s-hub sets each new 2k8s-edge node's `spec.podCIDR` from its
  `Site`'s range (a /26 by default), or from the default edge range for a node in no site, before
  the kubelet starts pods (D7). It records allocations in the `Site` status.
- **The upgrade controller in 2k8s-hub** walks an `EdgeNodeUpgrade`. For each node it cordons
  and drains the node, then sets the annotation `edge.2you.io/target-version`. When the node
  reports done, it uncordons the node. On failure it stops that group.
- **The node agent** downloads the versions it is told to use, from GitHub
  releases (D15). It checks them against the build's digests, replaces the binaries, restarts kubelet or itself,
  and reports in the Node condition `EdgeSoftwareCurrent` and the annotation
  `edge.2you.io/version`. A failed start rolls back to the previous binaries.
- **Config changes** in `2k8s-edge/kubelet-config` or the Node's labels are applied by the agent
  without a version change. This closes the `edge-node/kubectl-managed` exception for
  `clusterDNS`.
- **The provisioning API and Tekton** upgrade edge software by applying an `EdgeNodeUpgrade` and
  reading its status, not by running the installer over ssh on each node. The rolling 2k8s
  upgrade keeps its behaviour and API (R15); see below.
- **Status** comes from Node conditions, the `Site` status and `EdgeNodeUpgrade` status, all
  readable with kubectl.

### The rolling 2k8s upgrade on top of `EdgeNodeUpgrade` (R15)

What `main` does today [v: `openspec/specs/edge-node/node-upgrade/spec.md`; on `origin/main`:
the cluster's `upgrade` settings (`node_groups`, `drain_timeout`), the `upgrade-hosts` run,
`/webhook/nodes`, `2you.io/upgrade-cordon` in `upgrade-edge-node`, `2you.io/version` set by
`2k8s-edge-node-install.sh`], and where each piece goes. "2k8s side" means the provisioning API
and Tekton, not 2k8s-edge.

| Behaviour on `main` | With 2k8s-edge | Side |
|---|---|---|
| Groups from the cluster's `node_groups`, in parallel; one node at a time inside a group; the first failure stops its group | `spec.groups` from `node_groups`; `concurrency` 1 unless set. The API gets no concurrency field now | 2k8s-edge; the field is 2k8s side, later |
| Nodes no selector picks form a last group; overlapping selectors: the first wins; an invalid or repeated selector fails the upgrade before any node | the same rules in the upgrade controller; an invalid list sets condition `Invalid` and touches no node | 2k8s-edge |
| Pool and host upgrades (`upgrade-hosts`) name nodes; groups only partition the nodes given | `spec.nodes`: when set, only those nodes, split by the groups | 2k8s-edge |
| Drain before a Ready node, `drain_timeout`; a pod no controller owns fails the node; the cordon is the upgrade's through `2you.io/upgrade-cordon`; an operator's cordon stays; uncordon after success or failure | the same rules and the same annotation in the upgrade controller | 2k8s-edge |
| A not-Ready node is upgraded without a drain, which repairs a stuck node | a not-Ready node **with a tunnel** is upgraded without a drain: the agent runs under systemd, apart from the kubelet | 2k8s-edge |
| (the same, for a node with no tunnel) | stays `pending` in the status. Its repair is the node installer over ssh, as today, where the host is reachable; an edge behind NAT is no more reachable by ssh today | 2k8s side: `upgrade-hosts` falls back to the installer for a node with no tunnel [?: or the run reports it failed] |
| The node's build in the label `2you.io/version`, read by the API | 2k8s-hub sets `2you.io/version` when the node reports the target; the agent cannot, as NodeRestriction keeps a node off other labels | 2k8s-edge |
| `upgrade-cluster`: MicroK8s first, then the edges | after the core step a task creates an `EdgeNodeUpgrade` named after the run and waits for its condition `Complete` | 2k8s side |
| Run timeout and cancellation; `finally` uncordons | the run's `finally` sets `spec.stop: true`: no node starts, the node in progress ends and is uncordoned as on `main` | 2k8s side sets it; 2k8s-edge honours it |
| Results by host to `/webhook/nodes` | a task reads the status (failed, pending) and each named node's `2you.io/version`, and writes `nodes/<host id>.json` as today; no row per node in the CRD (D8) | 2k8s side |
| One upgrade run per cluster at a time (`409`) | kept by the API; the controller also refuses a second active `EdgeNodeUpgrade` touching the same node | both |
| During S9, KubeEdge and 2k8s-edge nodes in one cluster | the run splits the nodes: KubeEdge ones go through `upgrade-edge-node` as today, 2k8s-edge ones through `EdgeNodeUpgrade` | 2k8s side |

### CRD sketches

Illustrative only: field names are not settled; task 1.1 writes the schema.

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
  podCIDRAllocations: ...     # which ranges are given to which nodes
```

```yaml
apiVersion: edge.2you.io/v1alpha1
kind: EdgeNodeUpgrade
metadata:
  name: build-2027-01
spec:
  versions:
    kubelet: v1.34.x
    kubeApi: 0.9.0            # 2k8s-kube-api
  groups:                     # in parallel; concurrency nodes at a time inside each
  - selector: {matchLabels: {topology.2you.io/site: plant-a}}
    concurrency: 1
  - selector: {matchLabels: {upgrade-wave: "2"}}
    concurrency: 5
  nodes: []                   # pool/host upgrades name nodes; empty = all edge nodes
  drainTimeout: 10m
  stop: false                 # set by the run's finally on cancel or timeout
  # S9 adds a conversion mode that names nodes to move from KubeEdge
status:
  conditions: []              # Invalid, Complete
  upgraded: 40
  pending: [edge-0031]        # no tunnel
  failed:                     # counts and failures, not one row per node
  - {node: edge-0012, reason: "drain: pod default/debug has no controller"}
```

## Capabilities

### New Capabilities

- `2k8s-edge/node-lifecycle`: how edge software and settings are changed through the Kubernetes
  API, and what reports their state.

### Modified Capabilities

- `edge-node/kubectl-managed` and `edge-node/node-upgrade`: for 2k8s-edge nodes. Their deltas
  will be written when this stage starts, against the specs as they are then.

## Impact

- `api/`, `internal/controller`: CRD types and generated clients; the upgrade and `Site` status controllers in
  2k8s-hub; the agent part of `2k8s-kube-api`.
- 2k8s-hub's RBAC (`deploy/hub/rbac.yaml`): cordon, drain (list Pods, evictions), patch Node
  annotations and conditions, the two CRDs, list Calico IPPools, events, and the controllers' Lease.
- Edge node installer: bootstrap only.
- Provisioning API, Tekton `upgrade-cluster` and `upgrade-hosts`: edge nodes upgraded through
  `EdgeNodeUpgrade`.
- Releases of `2youio/2k8s-edge` with `2k8s-kube-api` and the upstream kubelet for amd64 and arm64,
  and the image `ghcr.io/2youio/2k8s-hub` (D15).
- Core install: ConfigMap `2k8s-edge/edge-artifacts` with the build's SHA-256 sums; the nodes' Role
  lets the agent read it.
- Edge firewalls: HTTPS to GitHub's release downloads, beside `ghcr.io`.
