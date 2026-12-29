# Design

Marks: [v] checked, with how; [i] inferred; [?] to check. "Source" is Kubernetes' EndpointSlice controller in 1.34.0, 1.37.0 and `master` of 2026-12.

## What Kubernetes does

- It writes a node's zone into an endpoint when it reconciles the Service [v: source, `reconciler.go`].
- When a Node's zone label changes, it queues only the Services whose topology hints were overloaded, not those with a pod there [v: source, `updateNode`].
- Any update of a Service queues it, also one of an annotation, and the reconciliation then replaces an endpoint whose zone differs [v: source].
- Else it comes to each Service with its resync, a period between 12 and 24 hours by default [i: `--min-resync-period`, 12 h].

All but the last seen in kind with 1.34 and 1.37: the old zone 45 s after the label, the new one 3 s after an annotation.

## Z1 — Touch the Service, not the slice

The annotation `edge.2you.io/zones-refreshed` gets the time as its value, so each try is a change. Kubernetes stays the only writer of endpoints.

Rejected: writing the zone into the EndpointSlices. It needs the right to write any endpoint's address, and competes with Kubernetes' controller.
The edge nodes looking up each endpoint's site: each would have to know all other nodes, also offline (D8). Deleting the slices: clients would see no
endpoints for a moment.

## Z2 — When it looks

- A 2k8s-edge node (`nodes.IsEdge`) has another `topology.kubernetes.io/zone` than before, or the label is gone.
- A node becomes a 2k8s-edge node, as after a conversion: its zone may have changed under KubeEdge.
- Once when a hub begins to lead: a zone may have changed while none did.

The work item is the cluster, not a node: changes within 5 seconds share one look, as when a whole site is labelled. A look lists the EndpointSlices in pages of 500, and keeps
only the names of Services to touch. Nothing is watched or cached: at 1000 nodes with DaemonSets on each, the slices are large, and zones seldom change. With 20 such DaemonSets and all zones wrong, a look keeps 1.4 MiB and makes 20
patches [v: a fake client, which gives all slices in one page and allocates 35 MiB].

## Z3 — Which Services

A Service is touched if one of its slices has an endpoint whose `nodeName` is a 2k8s-edge node of the cluster and whose `zone` is not that node's label, where no zone is the same as no label.
Left alone are:

- slices without the label `endpointslice.kubernetes.io/managed-by: endpointslice-controller.k8s.io`: written by hand, mirrored or another controller's. A touch would not change them.
- endpoints of nodes that are gone: Kubernetes deals with them.
- endpoints of other nodes, KubeEdge's too: the hub looks after its own nodes only. In a site with both kinds, the 2k8s-edge nodes so go by an
  old zone of a KubeEdge node that has moved. If a Service is touched for a 2k8s-edge node, Kubernetes corrects all its endpoints, also those.

A Service that has lost its selector or become an `ExternalName` keeps its slices, and Kubernetes no longer corrects them: it is touched in vain, up to
the event. To leave it out, the hub would have to read Services.

## Z4 — Again until it is right

Kubernetes' controller reads Nodes from a cache of its own, which may not have the new label yet when the Service changes; then it writes the old zone again, and nothing
tells it later. So the hub looks again after 10 seconds, and then after twice the time each, and touches what is still wrong. After 6 tries, some 10 minutes if there are few Services, it stops,
with a Warning event on each node concerned that names some of the Services, and why a patch was refused, if one was. The next change of a zone or of the leader starts anew.
If the first look finds nothing wrong, there is still a second: Kubernetes may only then write what it knew before the change.

Patches are limited to 10 per second, so more than about 500 Services take longer than a minute. Each makes one reconciliation in Kubernetes, and, where a zone was wrong, one change of a slice, which each edge
node with a watch gets, as with any change of an endpoint. A node may change its own zone label [v: NodeRestriction's list], so one that was taken over could
cause this again and again: the limit and the 5 seconds hold for all changes together.

## Z5 — Rights

RBAC cannot limit a patch to an annotation, and who can write any Service can lead its traffic elsewhere. A ValidatingAdmissionPolicy, as those in
`deploy/hub/policy.yaml`, refuses every update of a Service by the ServiceAccount of `2k8s-hub` that changes the spec, labels, finalizers, owners, `generateName` or
any other annotation. `failurePolicy: Fail`, as there. `managedFields` are left out: they change with each write. The policy sees a Service after
mutating webhooks: if one adds a label on each update, the hub's patches are refused, and the log and the event say so.

Without the right to list, as with an older manifest, the controller logs it once and tries again with the next change, or after 10 minutes: the new rights may come after the new hub. The other controllers go on.
Refused patches are tried again as in Z4: one Service that a webhook guards must not look like a missing right.
