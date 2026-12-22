# Design

Cross-stage decisions are D1–D16 in `openspec/reference/2k8s-edge/README.md`; this stage follows D7.
Marks: [v] checked, [i] inferred, [?] open.

## O1 — What ends a node's time offline

2k8s-edge sets no limit. What the node holds expires, with Kubernetes' defaults, counted from the loss
of the connection:

| What | How long | Then |
|---|---|---|
| **The kubelet's client certificate** | 5 weeks at the least, up to a year | the node cannot reconnect without a new bootstrap token |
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
