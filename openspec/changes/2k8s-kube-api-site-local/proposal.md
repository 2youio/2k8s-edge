# Proposal

Stage S6 of `openspec/reference/2k8s-edge/README.md` (R8; decisions D6, D8, D10). Needs S4.

## Why

A site's kube-proxy and coredns-edge must send traffic only to endpoints in the same site. Today
the fork's `range-nodegroup` topology does it in cloudcore, by KubeEdge NodeGroup
(`ke/site-cluster/endpoint-filtering/README.md`), with known gaps (`NeedFilter` checks only
`Items[0]`, paginated lists untested). NodeGroups go away with KubeEdge (D10).

## What Changes

- **`2k8s-kube-api` filters EndpointSlices** (`discovery.k8s.io/v1`) and Endpoints (`v1`) in every
  get, list and watch answer, JSON or protobuf: an endpoint stays when its `zone` is this node's
  site, or its `nodeName` is this node. A node in no site sees all endpoints, as in plain
  Kubernetes, unless `edge.2you.io/site-local=true`.
- **The site is the zone**: on edge nodes `topology.kubernetes.io/zone` SHALL equal
  `topology.2you.io/site`. The EndpointSlice controller already copies a node's zone into each
  endpoint [i: upstream EndpointSlice controller], so the filter needs no Node watch — at 10 000
  edges a watch of all Nodes on every edge would be the largest stream in the cluster (D8).
  `edge-zone.sh` sets the zone from the site label instead of from NodeGroups.
- **This node's site** comes from its own Node object, which `2k8s-kube-api` watches by
  `metadata.name` (the kubelet's identity may).
- **Watch events are rewritten**: an event whose filtered slice did not change is dropped; a slice
  that loses its last local endpoint is sent with no endpoints, not deleted; a change of this
  node's site re-sends every slice as MODIFIED.
- **Which clients are filtered**: every client on the node, platform or not, unless the Service
  carries `service.2you.io/site-local: "false"` (for Services that must reach any site, such as
  ones served only from core) [?: list such Services today].
- **The cache stores slices unfiltered**, so a site change needs no re-list.

## Capabilities

### New Capabilities

- `2k8s-edge/site-local-endpoints`: which endpoints an edge node's clients see.

### Modified Capabilities

None until S9 moves `site-local/*` onto it.

## Impact

- `cmd/2k8s-kube-api`: the filter for both encodings, list and watch.
- `ke/install/edge-zone.sh` and the node installer: the zone from the site label; a node in no
  site gets no zone.
- Live tests: the `ke/site-cluster/endpoint-filtering` checks, run against 2k8s-edge nodes in two
  sites, including paginated lists.
