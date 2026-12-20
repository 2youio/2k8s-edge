# Proposal

Stage S7 of `openspec/reference/2k8s-edge/README.md` (R7; decision D7). Needs S4.

## Why

An edge site must keep working for 24 hours without the core: workloads keep running and
serving, platform pods keep reading the API, and a node that reboots comes back. Today
MetaServer serves reads offline, but does not start offline (KEDEV-1080); edge pods are evicted
by the core after 300 s [?: checked on dev in task 1.1]; and nothing tests an outage longer than
minutes.

## What Changes

- **Offline token checks**: `2k8s-kube-api` caches the cluster's service account JWKS
  (`/openid/v1/jwks`) while online and, offline, accepts a token it has never seen by its
  signature, issuer, audience and `exp`, mapping it to its ServiceAccount's cache. The pod binding
  is not checked offline.
- **Token replay for the kubelet**: offline, a kubelet TokenRequest for a pod is answered with the
  last token issued for the same pod UID, ServiceAccount and audience while it has more than 1 hour
  left; with 48-hour tokens refreshed every 24 hours (`edge-node/offline-tokens`) that covers 24
  hours.
- **Start offline**: `2k8s-kube-api` starts and serves from its disk cache without the tunnel, so
  the kubelet and the platform DaemonSets come back after a reboot.
- **Writes offline** are refused with `503` and `Retry-After`; the kubelet retries pod and node
  status after reconnect. Nothing is queued.
- **No eviction for 24 hours (node autonomy)**: a controller in 2k8s-hub adds
  `node.kubernetes.io/unreachable` and `node.kubernetes.io/not-ready` `NoExecute` tolerations of
  86400 s to every pod bound to an edge node that has fewer, unless the pod opts out. The length
  per node comes from the label `edge.2you.io/autonomy-seconds` (default 86400).
- **Not covered**: a pod that needs a new pod-network sandbox offline (after a reboot, or a new
  pod) still needs Calico IPAM, which writes to the API (KEDEV-875). hostNetwork pods are not
  affected. Q6 of the reference holds the options.
- **A 24-hour outage test** in the acceptance suite.

## Capabilities

### New Capabilities

- `2k8s-edge/disconnected-operation`: what an edge node does, and does not do, for 24 hours without
  the core.

### Modified Capabilities

None until S9 moves `edge-node/offline-tokens` onto it.

## Impact

- `ke/2k8s-edge/kube-api`: JWKS cache, offline token validation, TokenRequest replay, cold start.
- `ke/2k8s-edge/hub`: the autonomy controller; RBAC `pods patch` (tolerations only), `nodes get`.
- Acceptance suite: a 24-hour partition scenario (D6 at 24 h), with and without a reboot.
