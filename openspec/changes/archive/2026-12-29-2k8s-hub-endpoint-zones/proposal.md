# Proposal

Stage S18 of `openspec/reference/2k8s-edge/README.md` (R8; decisions D6 and D8). Needs S6 and S8.

## Why

The site filter goes by the `zone` of an endpoint, which Kubernetes copies from the node's label when it processes the pod's Service. A node that
gets another zone later does not make it do so. Until the Service or its pods change, or Kubernetes' own resync comes, after 12 to 24 hours by default:

- **a node that joins a site:** the site's other nodes do not see the pods that run on it already;
- **a node that leaves one:** its old site still sees its pods, and may send them requests that do not arrive.

Today the docs tell the operator to restart the node's pods, which is easy to forget and interrupts them.

## What Changes

- **A controller in `2k8s-hub`** finds the Services whose endpoints have another zone than their nodes, and sets the annotation
  `edge.2you.io/zones-refreshed` on them. That makes Kubernetes process them, and write the zones.
- It looks when the zone of a 2k8s-edge node changes, when a node becomes one, and when a hub begins to lead the controllers.
- **Not covered: KubeEdge nodes.** If one changes its site, its endpoints keep the old zone as today, also for the 2k8s-edge nodes of a site with
  both kinds. Whoever moves it has to touch the Services or restart its pods, until the cluster has no KubeEdge nodes.
- **New rights of the hub:** list EndpointSlices and patch Services, in the whole cluster. An admission policy limits the second to that annotation.
- The docs tell to restart pods only for KubeEdge nodes.

## Capabilities

### Modified Capabilities

- `2k8s-edge/site-local-endpoints`: endpoints follow a node that changes its zone.

## Impact

- A new package `internal/controller/endpointzone`, `internal/controller/leader`, `deploy/hub/rbac.yaml`, `deploy/hub/policy.yaml`, docs, the
  cluster test's step "two nodes in one site". Nothing on the nodes.
- An installer that applies a release's hub without its rights gets a warning in the hub's log, and zones as today.
