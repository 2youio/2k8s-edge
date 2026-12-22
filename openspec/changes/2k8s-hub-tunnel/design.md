# Design

Cross-stage decisions are D1–D10 in `openspec/reference/2k8s-edge/README.md`. This file holds the
ones of this stage.

## T1 — WebSocket + yamux, not gRPC or HTTP/2 CONNECT

The edge must open the connection and the core must open streams back over it (S3). HTTP/2
allows only client-opened streams, so it needs a second protocol on top anyway. gRPC bidi streams
(Konnectivity's choice) frame packets in protobuf and add a dependency for no gain here. A
WebSocket upgrade passes HTTP proxies and L7 firewalls that allow only HTTPS; yamux on top gives
streams opened from either end, flow control per stream and keepalives.

## T2 — Bytes only

A stream's first frame names its target (`apiserver`, later `kubelet`); 2k8s-hub refuses any
other and then copies bytes. Edge clients do TLS to the apiserver's own address inside it, with
the cluster CA, so the apiserver authenticates the edge's own credentials. A compromised
2k8s-hub can drop or delay traffic, not read or forge it.

## T3 — The registry lives in the hubs' memory

Each hub keeps the set of nodes whose tunnels it holds, with a connect time, and sends the
changes to every peer; a peer that (re)joins gets the full set. Peers are the ready endpoints of
the headless Service `2k8s-edge/edge-hub-peers`. When two hubs claim a node (it reconnected
before the old tunnel timed out), the later connect wins and the other closes its tunnel. A hub
that leaves takes its claims with it. With 3–5 core nodes this is a full mesh of a handful of
connections; no API writes, no leader.

Rejected: a Lease per tunnel (D8: 10 000 Leases renewed every 10 s are 1000 writes/s on
k8s-dqlite, more than the kubelets' own node Leases); a Lease per hub with the node list in it
(10 000 names in one object rewritten on every connect).

## T4 — Reconnect and hand-over

The edge retries with a jittered backoff from 1 s up to 30 s, so a core restart does not bring
every edge back at once and a short outage costs seconds, not the ~37 s fixed sleep of edgehub
(`ke/tests/acceptance/FINDINGS.md`). A hub that gets SIGTERM turns its NLB health check off at
once, then closes its tunnels evenly over 60 s (`terminationGracePeriodSeconds` 90); with a third
of 10 000 edges on it that is about 55 reconnects a second for the others to absorb.

## T5 — Capacity

At 10 000 edges and 3 core nodes, a hub holds about 3 400 tunnels (5 000 with one core node
down). Budget per tunnel: one TLS session, a yamux session, two goroutines idle; target under
100 KiB each, so under 0.5 GiB per hub at 5 000 [?: measured in task 6.1]. Keepalive every 30 s
keeps NAT mappings and the NLB's 350 s idle timeout open.

## T6 — Certificates

The tunnel listener's certificate names the NLB DNS name and is signed by a CA kept in
`2k8s-edge/2k8s-hub-ca`; edges get that CA at install. The edge's client certificate is the
kubelet's (S2); until then a bootstrap token. The tunnel's identity must match the node name the
stream claims.

## Verification plan

- [?] NLB TCP listener to a `hostNetwork` port on every core node works as 10000-10004 do.
- [?] TokenReview accepts bootstrap tokens on MicroK8s (also S2's first task).
- [?] Memory per tunnel (T5) and hand-over rate (T4): task 6.
