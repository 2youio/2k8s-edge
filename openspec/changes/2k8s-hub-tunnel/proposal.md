# Proposal

Stage S1 of `openspec/reference/2k8s-edge/README.md` (R1, R2, R10, R11; decisions D2, D8, D9).

## Why

KubeEdge is to be replaced (reference README). Every later stage rides on one thing: an edge
that may sit behind NAT or a firewall opens a connection to the core, and both sides reach each
other through it. cloudcore does this today with one replica and four NLB ports
(10000-10004), and acts for the edge with its own broad rights. This stage builds the core side
first, `2k8s-hub`, highly available and sized for 10 000 edges, with the smallest edge side that
proves it.

## What Changes

- **`2k8s-hub`**, a Go service in `cmd/2k8s-hub`, as a DaemonSet in namespace `2k8s-edge`
  on every core node, `hostNetwork`. It accepts one tunnel per edge node: WebSocket over TLS,
  yamux streams inside.
- **Authentication of the tunnel**: a client certificate of the cluster CA naming
  `system:node:<name>` in group `system:nodes`, or a bootstrap token checked by TokenReview,
  which may only reach the apiserver (for the node's CSR).
- **Edge→core streams reach only the kube-apiserver**, spliced as bytes: TLS runs end to end
  between the edge client and the apiserver, and 2k8s-hub holds no rights to act for an edge.
- **HA without a leader** (D9): every 2k8s-hub is active; the NLB spreads edges over them; when
  one stops, its edges reconnect to the others. The hubs find each other through the
  EndpointSlices of a headless Service and tell each other, over a peer port, which nodes' tunnels
  each holds. A stream for a node held elsewhere is forwarded to its holder. Nothing about tunnels
  is written to the API (D8: Leases per tunnel would cost the datastore up to 1000 writes/s at
  10 000 edges).
- **Graceful hand-over**: a 2k8s-hub that is stopping (rolling upgrade, node drain) closes its
  tunnels spread over 60 s, so its edges move to the other hubs without a reconnect storm.
- **`2k8s-kube-api` in pass-through mode**: a Go binary in `cmd/2k8s-kube-api` that listens on
  `127.0.0.1:10550`, keeps the tunnel up and forwards each local TCP connection to the apiserver
  through it. No cache yet.
- **NLB**: one more TCP listener to the 2k8s-hub port on every core node, health-checked on
  2k8s-hub's readiness, behind the cluster's edge prefix list as 10000-10004 are when
  `secure_edge` is on.
- **Node status the core alone sees** (D13): 2k8s-hub sets the Node condition `EdgeConnected`,
  written only on a change that has held for 30 s.
- **Metrics and alerts**: tunnels held per hub, connects and disconnects by reason, stream counts,
  bytes, peer forwarding; alert when an edge node's tunnel has been down for 10 minutes, and when
  hubs disagree about a holder for longer than a minute.

## Capabilities

### New Capabilities

- `2k8s-edge/hub-tunnel`: the tunnel between an edge node and the core, its authentication,
  routing, HA and capacity.

### Modified Capabilities

None. KubeEdge nodes are not touched.

## Impact

- New: `cmd/2k8s-hub` and `cmd/2k8s-kube-api` (one Go module, this repository), images in ECR, build in `ke/build/build.sh`.
- Installer: the DaemonSet, its headless Service and RBAC (`tokenreviews create`, read
  EndpointSlices in `2k8s-edge`, `nodes get` and `list` to compare `EdgeConnected` with what it
  should be, `nodes/status patch`), a CA and serving certificate for the NLB name, the NLB listener
  and security group rule (`2k8s-create-nlb.sh`, `2k8s-core-install-tekton.sh`),
  `docs/secure-edge.md`.
- No change for KubeEdge nodes or cloudcore.
