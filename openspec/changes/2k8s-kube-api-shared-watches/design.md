# Design

Cross-stage decisions are D1–D15 in `openspec/reference/2k8s-edge/README.md`. Marks: [v] checked,
[i] inferred, [?] to check.

## W1 — Authorization and data are separated

S4 authorizes a client by the answer the apiserver gives it. A shared watch breaks that link, so the
check has to be made explicitly. `2k8s-kube-api` sends a `SelfSubjectAccessReview` with the client's
own token, or the kubelet's certificate, for `list` and `watch` in the scope the client asked for:
one namespace or all. The apiserver decides with its real rules. Creating these reviews is allowed to
every authenticated client by `system:basic-user` [i: Kubernetes default roles; ?: MicroK8s].

An allowed answer is kept for 5 minutes, about as long as S4 runs an upstream watch before renewing
it (5 to 10 minutes), so a revoked right lasts no longer than today.

Rejected:

- **A local RBAC evaluation**, as MetaServer does: the rules on the node can be out of date, and other
  authorizers (Node, webhook) are not covered.
- **A list with `limit=1`** as the check, as S4 does for a second watcher: it proves `list`, not
  `watch`.

A client that is allowed only through a selector (the node authorizer and a node's own Pods) is
refused by the review of the whole scope, and stays on its own watch. That is the wanted result.

## W2 — The watch borrows a client's credentials

The shared watch must read the whole resource. Options:

| Whose credentials | For | Against |
|---|---|---|
| **A client that may read the whole resource** (chosen) | no new rights; nobody can gain a right by the sharing | needs such a client on the node; the holder can go |
| A ServiceAccount of `2k8s-kube-api` | always there | new standing read rights on every edge node; a compromised node reads all listed resources |
| The node's own identity | already on the node | the same, by widening `system:nodes` for core nodes too |

When the holder's token expires, its right is refused or its last watch ends, the shared watch
moves to another allowed client and resumes from the same `resourceVersion`. When no client may read
the whole resource, there is no sharing, and each client gets its own watch as in S4.

## W3 — The whole resource, filtered locally

Clients of the same resource rarely send the same selector, so sharing equal selections only would
save little [i: ?: list the real selectors, task 1.1]. The shared set is therefore the whole
resource, and each client's namespace, label and field selectors are applied on the node. S4 already
does this for offline lists. For watches it adds one rule: an object that stops matching a selector
is sent as `DELETED`, one that starts matching as `ADDED`, as the apiserver does.

The cost: a resource that every client reads through a narrow selector comes over the tunnel whole.
Such a resource should not be listed.

A field selector the cache does not support is not served from the shared set.

## W4 — What is deduplicated

| Request | Listed resource |
|---|---|
| Watch | from the shared set |
| List or get with `resourceVersion=0`, or with one the set has reached | from the shared set, while its watch is live |
| List or get with no `resourceVersion` | to the apiserver, as the client: it asks for the newest state |
| Writes, subresources, Tables | to the apiserver, as the client |

Informers list first with `resourceVersion=0` [i: client-go's reflector], so their first list is
deduplicated too.

## W5 — Offline

The last answer to each client's review is stored with its time. While the tunnel is down, a client
is served from the shared set if its last answer was "allowed", as S4 serves what the identity had
read before. A client never reviewed gets `503`.

## W6 — What may be listed

Good candidates are resources that several clients on a node read in full and that hold nothing
confidential: Services, EndpointSlices, Calico's cluster-wide CRs. `secrets` is refused by the code
and not only by documentation, because one mistake in the sharing would hand them to the wrong pod.
ConfigMaps are allowed but often hold credentials in practice; the documentation says so.

A wrong entry (Secrets, an unknown resource, a malformed line) is skipped, logged and shown as a
metric. The other entries still work.

## W7 — Why not in the hub

One watch per resource and hub, instead of one per node, would save far more: the watch count would
no longer grow with the edges. But the hub would have to end the clients' TLS and hold read rights for
every listed resource, so a compromised hub or a bug there would reach every node. That gives up D2.
If S10 shows that sharing on the node is not enough, that trade is a decision of its own, beside the
other options in S10's proposal.
