# Proposal

Stage S1 of `openspec/reference/2k8s-edge/README.md` (R1, R2, R10, R11; decisions D2, D8, D9, D13).

## Why

Every later stage rides on one thing: an edge that may sit behind NAT or a firewall opens a connection to
the core, and both sides reach each other through it. This stage builds the core side, `2k8s-hub`, highly
available and sized for 10 000 edges, and the edge's end of the tunnel in `2k8s-kube-api`.

## What Changes

- **`2k8s-hub`**, a Go service in `cmd/2k8s-hub`, as a DaemonSet in namespace `2k8s-edge` on every
  control plane node, `hostNetwork`. It accepts one tunnel per edge node: WebSocket over TLS, yamux
  streams inside.
- **Authentication of the tunnel**: a client certificate of the cluster's client CA naming
  `system:node:<name>` in group `system:nodes`, or a bootstrap token of group
  `system:bootstrappers:2k8s-edge` checked by TokenReview, which may only reach the apiserver (for the
  node's CSR).
- **Edge→core streams reach only the kube-apiserver**, spliced as bytes: TLS runs end to end
  between the edge client and the apiserver, and 2k8s-hub holds no rights to act for an edge.
- **HA without a leader** (D9): every 2k8s-hub is active; when one stops, its edges reconnect to the
  others. The hubs find each other through the EndpointSlices of a headless Service and tell each other,
  over a peer port, which nodes' tunnels each holds. A stream for a node held elsewhere is forwarded to
  its holder. Nothing about tunnels is written to the API (D8).
- **Graceful hand-over**: a 2k8s-hub that is stopping (rolling upgrade, node drain) closes its
  tunnels spread over 60 s, so its edges move to the other hubs without a reconnect storm.
- **The hubs make their own certificates** from a CA that the first of them creates.
- **The edge's end**: `2k8s-kube-api` keeps the tunnel up, with a jittered backoff and `HTTPS_PROXY`.
- **One port**, 10443, on every control plane node. A TCP load balancer in front of it is optional.
- **Node status the core alone sees** (D13): the Node condition `EdgeConnected`, written only on a
  change that has held for 30 s.
- **Metrics**: tunnels held per hub, connects and disconnects by reason, stream counts, bytes, peer
  forwarding, and per node whether its tunnel is up. Alerts are the cluster's own.

## Capabilities

### New Capabilities

- `2k8s-edge/hub-tunnel`: the tunnel between an edge node and the core, its authentication,
  routing and HA.

### Modified Capabilities

None.

## Impact

- `cmd/2k8s-hub`, `internal/hub`, `internal/hubtls`, `internal/tunnel`.
- `deploy/hub`: the DaemonSet, its headless Service and RBAC.
