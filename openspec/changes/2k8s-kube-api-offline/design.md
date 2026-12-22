# Design

Cross-stage decisions are D1–D16 in `openspec/reference/2k8s-edge/README.md`; this stage follows D7.
Marks: [v] checked, [i] inferred, [?] open.

## O1 — What ends a node's time offline

2k8s-edge sets no limit. What the node holds expires, with Kubernetes' defaults, counted from the loss
of the connection:

| What | How long | Then |
|---|---|---|
| **The kubelet's client certificate** | 5 weeks at the least, up to a year | the node cannot reconnect without a new bootstrap token |
| The certificate for `kubernetes.default` (S15) | the same, by its signer | pods cannot open connections to the API until the node has reconnected and got another |
| Default ServiceAccount tokens | about a year | the pod's API reads are refused with `401` |
| Tokens with a lifetime or audience of their own | their own lifetime | the same, and the pod may not restart |
| Certificates and secrets of applications | their own, often 90 days | up to the application |

- **The kubelet's certificate comes first.** It is valid for a year [v: Kubernetes v1.34.2,
  `pkg/controller/certificates/signer/config/v1alpha1/defaults.go`], and the kubelet renews it after
  70 to 90% of that [v: client-go, `util/certificate/certificate_manager.go`]. A connection lost just
  before a renewal leaves 10% of a year, 36 days.
- **Default tokens** are renewed about every hour while online, and the apiserver makes each valid for
  a year [v: `pkg/serviceaccount/claims.go`].
- **Clusters differ.** `--cluster-signing-duration` changes the first row. An external token signer or
  a provider's settings can shorten the second (S11, M7).
- **The node's clock** decides all of them. One that drifts offline moves every date.

After the first row's date the node's pods run on, but they are not restarted or changed. Accepting the
expired certificate locally would not help: the kubelet stops presenting it [v: client-go's certificate
manager]. The node comes back when `join.sh` runs again with a new bootstrap token; its cache and its
Node are kept.

## O2 — Nothing of ours may be shorter

Anything of 2k8s-edge that ages would become a hidden limit, so while the tunnel is down nothing is
dropped by age: cached objects, discovery documents, stored tokens and keys. The serving certificate
of `2k8s-kube-api` is valid for 10 years and renewed after 70 to 90% of that, which leaves a year at the least; it is good
for 127.0.0.1 only.

## O3 — No eviction by default, and its price

Pods on edge nodes tolerate `unreachable` and `not-ready` without a time limit. The core cannot tell a
dead node from a disconnected one, so the pods of a dead node are not started elsewhere until someone
deletes it. A `Site` or a node can set `autonomySeconds` where moving on matters more, and a pod can
opt out.

## O4 — Pods that restart offline are shown at their new addresses

After the edge's host restarts, every pod on the pod network gets a new sandbox and so a new address.
Only the EndpointSlice controller, on the core, could put it into the EndpointSlices: offline, kube-proxy
goes on sending to the old one, and each Service on the node is dead [v: CI run 51101894609, all eight
clusters].

**Decision.** `2k8s-kube-api` keeps the pod statuses that the kubelet could not deliver, and shows them to
the node's clients.

- **What is kept.** The kubelet's `PATCH` of `pods/<name>/status` that does not reach the apiserver is
  applied to the pod as stored, and the resulting status is kept on disk by the pod's UID. Only one that
  changes the phase, the addresses or whether the pod is ready counts. A patch that the apiserver itself
  refuses is not kept.
- **Who can.** Only a client with this node's kubelet certificate, and only for a pod that is stored
  with this node as its `spec.nodeName` and has the patch's UID. The stored objects stay as the
  apiserver sent them: the statuses are laid over the answers.
- **What is shown.** The pod with that status; in EndpointSlices and Endpoints the endpoints whose
  `targetRef` has its UID, at the new address of the same family, ready or not as the pod is. An endpoint
  is made not ready only if its Service is stored and has no `publishNotReadyAddresses`. The site filter
  comes after.
- **The kubelet does not see it.** Its status manager reads the pod first and sends nothing if the status
  is there already [v: `pkg/kubelet/status/status_manager.go`]. It sees pods as the apiserver has them, so
  it sends the patch until that is delivered. Nothing is queued or replayed.
- **No `Retry-After`** on this refusal. client-go repeats a request with it ten times, for 50 s, and the
  status manager sends one pod after the other [v: the same run]: with 20 pods the last address would be
  known after a quarter of an hour. Without it the kubelet tries all pods again every 10 s.
- **When it ends.** The apiserver accepts the patch, or the kubelet's own watch shows the same status (the
  answer was lost), or it refuses the patch for good, or the pod is gone. From then on the apiserver's pod is shown. In endpoints the old
  address is still replaced for 30 s, until the controller has caught up; anything else that they say is
  shown at once.
- **How often.** Clients see a first report after 0.1 s, further ones once a second at most: after a restart
  those of all pods come within seconds, and each change makes the node read the sets that are watched.
- **Watches.** Objects that look different are sent as `MODIFIED` at the `resourceVersion` they have, as when
  the node changes its site. No `resourceVersion` is made up. A client that resumes from before the change
  gets the set again, also after a restart of `2k8s-kube-api`; one that resumes from after it gets nothing
  twice.

**Not chosen: keep the old address.** It would need no overlay, but the address is the CNI plugin's to
give: each has its own IPAM and state (`host-local` files, Calico blocks), and the runtime asks with a new
sandbox ID. `host-local` even goes on from the last address given, so as not to use one again soon. We would
have to replace or patch the cluster's CNI, which 2k8s-edge must not depend on.

**Not chosen: write EndpointSlices of our own.** They would need names, `resourceVersion`s and an end, and
would be shown beside the stale ones.

**Limits.** Other nodes of the same site cannot know the new address while they are offline: they get it from
the core. Until then their connections to the pod fail. A node that is online while this one is not is in the
same position. A NetworkPolicy that the CNI enforces with data of its own, not from the node's API, does not
know the address either [i].
