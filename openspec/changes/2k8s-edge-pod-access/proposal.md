# Proposal

Stage S15 of `openspec/reference/2k8s-edge/README.md` (R3, R14, R16; decision D17). Needs S3, S6 and
S14.

## Why

Two connections that any cluster has do not work with edge nodes:

- **The core to a pod on an edge.** The apiserver calls webhooks and aggregated APIs, and carries
  `kubectl proxy`, to the address of a pod or a Service. An edge pod's address is behind NAT.
- **A pod on an edge to `kubernetes.default`.** Its address is the apiserver's, which has neither node
  nor site, so the site filter (D6) leaves the Service with no endpoint. Any program with in-cluster
  config depends on it: operators, most Helm charts, `kubectl` in a pod.

S13 read the conformance tests for what they need: 36 of 424 want the first, 2 the second (one is in both). Without
them "full conformance" (goal 2) cannot be reached.

## What Changes

- **`2k8s-hub` takes the apiserver's connections to edge pods into the tunnel.** They arrive on the way
  S3 and S14 made for kubelets. The hub finds the edge node by the pod's address, or for a Service
  picks a ready endpoint itself, and opens a stream to that node. Anything not on an edge is dialled as
  today.
- **`2k8s-kube-api` connects such a stream to a pod of its own node only**, never to the host or
  beyond the node.
- **`kubernetes.default` leads to the node's own `2k8s-kube-api`.** The site filter answers the
  Service's endpoints with a local address, so pods get the cache, their own credentials upstream and
  reads offline, like every other client of the node.
- **Pods trust it as they trust the apiserver.** The cluster signs a certificate for the Service's names and address on
  the node's request, which `2k8s-hub` approves for exactly these. Nothing in a pod's files differs from other nodes.

Not a goal: a pod network between core and edge. Connections of ordinary core pods to edge pods stay
what the cluster's CNI makes of them.

## Capabilities

### New Capabilities

- `2k8s-edge/pod-access`: what the core may reach in pods of an edge node, and how those pods reach the
  API as `kubernetes.default`.

### Modified Capabilities

- `2k8s-edge/kubelet-access` (S3): "only the kubelet's port" becomes "the kubelet's port and pods".
- `2k8s-edge/site-local-endpoints` (S6): `default/kubernetes` is rewritten, not emptied.

## Impact

- `internal/hub`: Services and EndpointSlices watched by the hub, choice of an endpoint, a `pod` stream.
- `cmd/2k8s-kube-api`: the `pod` stream, a listener that pods can reach and its certificate, the
  endpoints of `default/kubernetes` in the cache's view.
- `internal/controller/csr`, `internal/clustercheck`: approval of that certificate, and whether the cluster signs it.
- RBAC of `2k8s-hub`: get the Service `default/kubernetes`; list and watch Services and EndpointSlices.
- S13's exceptions for these tests go.
