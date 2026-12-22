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

- **`2k8s-hub` takes the apiserver's connections to edge pods into the tunnel.** On the control plane's hosts a
  mark, a route and a socket bring them to the hub, after kube-proxy has translated a Service's address. The hub finds the edge
  node by the pod's address and opens a stream to it. It is off by default.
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

- `2k8s-edge/site-local-endpoints` (S6): `default/kubernetes` is rewritten, not emptied.

## Impact

- `internal/podway`, and the container `redirect` of the hub's DaemonSet: the way through the host.
- `internal/hub`: the podCIDRs of edge nodes, a `pod` stream.
- `cmd/2k8s-kube-api`: the `pod` stream, a listener that pods can reach and its certificate, the
  endpoints of `default/kubernetes` in the cache's view.
- `internal/controller/csr`, `internal/clustercheck`: approval of that certificate, and whether the cluster signs it.
- RBAC of `2k8s-hub`: get the Service `default/kubernetes`.
- S13's exceptions for these tests hold only while it is turned off.
