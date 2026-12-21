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
- **The node agent** downloads the versions it is told to use, from the build's artefact store and
  through the tunnel. It checks their digests, replaces the binaries, restarts kubelet or itself,
  and reports in the Node condition `EdgeSoftwareCurrent` and the annotation
  `edge.2you.io/version`. A failed start rolls back to the previous binaries.
- **Config changes** in `2k8s-edge/kubelet-config` or the Node's labels are applied by the agent
  without a version change. This closes the `edge-node/kubectl-managed` exception for
  `clusterDNS`.
- **The provisioning API and Tekton** upgrade edge software by applying an `EdgeNodeUpgrade` and
  reading its status, not by running the installer over ssh on each node.
- **Status** comes from Node conditions, the `Site` status and `EdgeNodeUpgrade` status, all
  readable with kubectl.

### CRD sketches

Illustrative only: field names are not settled; task 1.1 writes the schema.

```yaml
apiVersion: edge.2you.io/v1alpha1
kind: Site
metadata:
  name: plant-a               # the topology.2you.io/site value
spec:
  autonomySeconds: 86400      # how long pods stay through a disconnect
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
  drainTimeout: 10m
  # S9 adds a conversion mode that names nodes to move from KubeEdge
status:
  upgraded: 40
  pending: 2
  failed: [edge-0012]         # counts and failures, not one row per node
```

## Capabilities

### New Capabilities

- `2k8s-edge/node-lifecycle`: how edge software and settings are changed through the Kubernetes
  API, and what reports their state.

### Modified Capabilities

- `edge-node/kubectl-managed` and `edge-node/node-upgrade`: for 2k8s-edge nodes. Their deltas
  will be written when this stage starts, against the specs as they are then.

## Impact

- `ke/2k8s-edge`: CRD types and generated clients; the upgrade and `Site` status controllers in
  2k8s-hub; the agent part of `2k8s-kube-api`.
- 2k8s-hub's RBAC: cordon, drain (evictions), patch Node annotations and conditions, and the two
  CRDs.
- Edge node installer: bootstrap only.
- Provisioning API, Tekton `upgrade-cluster` and `upgrade-hosts`: edge nodes upgraded through
  `EdgeNodeUpgrade`.
- Artefact delivery: binaries served to edges through the tunnel. Which store serves them is
  open [?: S3 over a presigned URL or an in-cluster cache on core].
