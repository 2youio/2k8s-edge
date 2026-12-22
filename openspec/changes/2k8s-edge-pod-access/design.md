# Design

Cross-stage decisions are D1–D17 in the reference. Marks: [v] checked, [i] inferred, [?] open.

## A1 — From an address to a node

| Target the apiserver asks for | Edge node found by |
|---|---|
| Pod address | the node whose `spec.podCIDR` has it |
| Service address, as for webhooks and aggregated APIs unless the apiserver routes to endpoints itself [i: `--enable-aggregator-routing`] | a ready endpoint the hub picks; its `nodeName` |
| Endpoint of a `hostNetwork` pod | the endpoint's `nodeName`; its address may repeat between sites, so it is never used to find the node |

The hub picks an endpoint on the core when there is one. It is nearer, and works when edges are away.

## A2 — What this opens, and what it must not

The hub can then reach pods, not only kubelets, and a pod often speaks plain HTTP. So:

- only the apiserver may ask, over the ways of S3 and S14, which nobody else can use;
- the edge connects only to addresses in its own `podCIDR`, or to a port that a `hostNetwork` pod of an
  endpoint uses; never to other ports of the host, loopback, or the site's network;
- a cluster can turn it off, and then has S3's rule;
- NetworkPolicies still hold for pods as they do for connections from their own node [?: what each CNI
  makes of them].

A hub that is taken over could read plain HTTP between the apiserver and edge pods. Webhooks and
aggregated APIs use TLS, checked by the apiserver.

## B1 — Whose certificate `kubernetes.default` shows

Clients check the certificate for `kubernetes.default.svc` or the Service's address, against
`ca.crt` in their token volume.

| Option | For | Against |
|---|---|---|
| **A CA made on each node, added to `ca.crt` as the kubelet reads it** (chosen) | its key never leaves the node, and only that node's pods trust it; reads work offline | the ConfigMap a pod mounts differs from the one in the API |
| A certificate of the cluster's CA for the apiserver's names, on every edge | nothing to rewrite | one stolen from an edge passes for the apiserver everywhere (against R16) |
| Passing the bytes through the tunnel to the real apiserver | no certificate at all | no cache, no reads offline, no site filter |

A program that pins the cluster's CA some other way than `ca.crt` does not trust the node. It can use
the third way if one is offered beside it [?].

## B2 — The address pods use

`2k8s-kube-api` listens on `127.0.0.1` only, which pods on the pod network cannot reach. It needs an
address on the host that pods can and the site's network cannot [?: an address on a dummy interface, as
S14 may already have]. A pod authenticates with its token as every client does, so a listener that others
reach gives them nothing, but it should not be there.
