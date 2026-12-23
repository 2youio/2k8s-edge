# Proposal

Stage S6 of `openspec/reference/2k8s-edge/README.md` (R8; decisions D6, D8, D10). Needs S4.

## Why

A site is a group of edge nodes whose pods reach each other, but not those of other sites. A site's kube-proxy and DNS must
send traffic only to endpoints in the same site. Plain Kubernetes shows every endpoint to every node.

## What Changes

- **`2k8s-kube-api` filters EndpointSlices** (`discovery.k8s.io/v1`) and Endpoints (`v1`) in every
  get, list and watch answer, JSON or protobuf: an endpoint stays when its `zone` is this node's
  site, or its `nodeName` is this node, or it has neither, as one written by hand for something outside the cluster. A node in no site sees all endpoints, as in plain
  Kubernetes. `edge.2you.io/site-local` on the node, or `siteLocal` of its `Site`, turns the filter on or off
  whatever the site.
- **Endpoints (`v1`) have no zone**: only the node's own addresses, and those with no node, stay there. Clients that need the site read
  EndpointSlices.
- **The site is the zone**: on edge nodes `topology.kubernetes.io/zone` SHALL equal
  `topology.2you.io/site`. The EndpointSlice controller already copies a node's zone into each
  endpoint when it writes it [v: Kubernetes v1.34, `endpointslice_controller.go`], so the filter needs no Node watch — at 10 000
  edges a watch of all Nodes on every edge would be the largest stream in the cluster (D8).
  Whoever joins a node sets both labels; a later change of them reaches endpoints of running pods only
  when these are written again.
- **This node's site** comes from its own Node object, which `2k8s-kube-api` watches by
  `metadata.name` (the kubelet's identity may).
- **Watch events are rewritten**: an event whose filtered slice did not change is dropped; a slice
  that loses its last local endpoint is sent with no endpoints, not deleted; a change of this
  node's site sends each slice that now looks different as MODIFIED.
- **Which clients are filtered**: every client on the node, unless the Service
  carries `service.2you.io/site-local: "false"` (for Services that must reach any site). `default/kubernetes` is S15's.
- **The cache stores slices unfiltered**, so a site change needs no re-list.

## Capabilities

### New Capabilities

- `2k8s-edge/site-local-endpoints`: which endpoints an edge node's clients see.

### Modified Capabilities

None.

## Impact

- `internal/kubeapi/sitelocal`, `internal/kubeapi/cache`: the filter for both encodings, list and watch.
- `docs/install.md`: sites and their labels.
