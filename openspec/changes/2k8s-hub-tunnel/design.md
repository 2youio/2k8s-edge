# Design

Cross-stage decisions are in `openspec/reference/2k8s-edge/README.md`. This file holds the ones of this
stage. Marks: [v] checked, [i] inferred, [?] open.

## T1 — WebSocket + yamux, not gRPC or HTTP/2 CONNECT

The edge must open the connection and the core must open streams back over it (S3). HTTP/2
allows only client-opened streams, so it needs a second protocol on top anyway. gRPC bidi streams
(Konnectivity's choice) frame packets in protobuf and add a dependency for no gain here. A
WebSocket upgrade passes HTTP proxies and L7 firewalls that allow only HTTPS; yamux on top gives
streams opened from either end, flow control per stream and keepalives.

## T2 — Bytes only

A stream's first frame names its target: `apiserver` from the edge, `kubelet` from the core (S3); 2k8s-hub
refuses any other and then copies bytes. Edge clients do TLS to the apiserver inside it, with
the cluster CA, so the apiserver authenticates the edge's own credentials. A compromised
2k8s-hub can drop or delay traffic, not read or forge it.

## T3 — The registry lives in the hubs' memory

Each hub keeps the set of nodes whose tunnels it holds, with a connect time, and sends the
changes to every peer; a peer that (re)joins gets the full set. Peers are the endpoints of
the headless Service `2k8s-edge/edge-hub-peers`. When two hubs claim a node (it reconnected
before the old tunnel timed out), the later connect wins and the other closes its tunnel. A hub
that leaves takes its claims with it. With 3–5 core nodes this is a full mesh of a handful of
connections; no API writes, no leader.

Rejected: a Lease per tunnel (D8: 10 000 Leases renewed every 10 s are 1000 writes/s, more than the
kubelets' own node Leases); a Lease per hub with the node list in it (10 000 names in one object
rewritten on every connect).

## T4 — Reconnect and hand-over

The edge retries with a jittered backoff from 1 s up to 30 s, so a core restart does not bring
every edge back at once and a short outage costs seconds. A hub that gets SIGTERM is not ready at once,
then closes its tunnels evenly over 60 s, those with open `exec` or `logs` last
(`terminationGracePeriodSeconds` 90); with a third of 10 000 edges on it that is about 55 reconnects a
second for the others to absorb.

## T5 — Capacity

At 10 000 edges and 3 core nodes, a hub holds about 3 400 tunnels (5 000 with one core node
down). Budget per tunnel: one TLS session, a yamux session, two goroutines idle; target under
100 KiB each, so under 0.5 GiB per hub at 5 000 [?: measured in S10]. A keepalive every 30 s
keeps NAT mappings and a load balancer's idle timeout open.

## T6 — Certificates

The first hub makes a CA and keeps it in Secret `2k8s-edge/2k8s-hub-ca`; its certificate is in the ConfigMap
of the same name. Each hub signs its own certificates with it, in memory, for 90 days: one for the tunnel, with the
names in `--tunnel-names`, which are those in the edges' `HUB_URL`, and one for its peers. Edges get the CA when they
join and keep it up to date from the ConfigMap. The edge's client certificate is the kubelet's (S2); until then a
bootstrap token. A tunnel opened with a token ends after 10 minutes.

The CA of the client certificates is the one that every apiserver publishes in
`kube-system/extension-apiserver-authentication`, unless `--client-ca` names a file.

## Not verified on a cluster

CI's clusters have one control plane node, so one hub. Peers, two claims, a hub that goes and a rolling upgrade are
tested in one process only (`internal/hub`). Memory per tunnel (T5) and the hand-over rate (T4) are S10's.
