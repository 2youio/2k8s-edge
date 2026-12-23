# Proposal

Stage S7 of `openspec/reference/2k8s-edge/README.md` (R7; decision D7). Needs S4.

## Why

An edge site must keep working without the core, for as long as what its nodes hold is valid (D7):
workloads keep running and serving, DaemonSets keep reading the API, and a node that reboots comes back.

## What Changes

- **Offline token checks**: `2k8s-kube-api` reads the cluster's service account JWKS
  (`/openid/v1/jwks`) as the node while online and, offline, accepts a token it has never seen by its
  signature, issuer, audience and `exp`, mapping it to its ServiceAccount's cache. The pod binding
  is not checked offline.
- **Token replay for the kubelet**: offline, a kubelet TokenRequest for a pod is answered with the
  last token issued for the same pod UID, ServiceAccount and audience while its own `exp` is more
  than 1 hour away. Most pods use the default token: its
  `status.expirationTimestamp` says 1 hour, but the apiserver extends `exp` to a year [v: Kubernetes v1.38.0 source,
  `pkg/registry/core/serviceaccount/storage/token.go:282-300`;
  `--service-account-extend-token-expiration` is on by default; CI: kubeadm, k3s, MicroK8s], so the rule reads `exp`; going by the status, no such pod would start after an
  offline reboot. The kubelet returns a fetched token
  without checking its expiry [v: `GetServiceAccountToken`, `pkg/kubelet/token/token_manager.go`].
  Tokens with a short custom audience or lifetime are not extended: their pods may not start.
- **Start offline**: `2k8s-kube-api` starts and serves from its disk cache without the tunnel, so
  the kubelet and the node's pods come back after a reboot.
- **Writes offline** are refused with `503`; the kubelet retries pod and node
  status after reconnect. Nothing is queued.
- **Services follow pods that restart offline** (design.md, O4): the status that the kubelet could not
  deliver is shown to the node's clients, in Pods, EndpointSlices and Endpoints.
- **No eviction (node autonomy)**: a controller in 2k8s-hub adds
  `node.kubernetes.io/unreachable` and `node.kubernetes.io/not-ready` `NoExecute` tolerations without
  `tolerationSeconds` to every pod bound to an edge node, unless the pod opts out. A `Site`'s
  `autonomySeconds` or the node label `edge.2you.io/autonomy-seconds` sets a limit instead.
- **Nothing of ours expires offline** (design.md, O1 and O2): cached objects, discovery and stored tokens are kept while the
  tunnel is down, whatever their age.
- **Pods restart offline, pod network included** (D7), if the node's CNI gives addresses without a call to the API. The CNI
  config of `2k8s-edge-daemonsets.yaml` does: `ptp` and `host-local` on `Node.spec.podCIDR`. The podCIDR comes from
  the node's `Site` range (S8), or from kube-controller-manager.
- **Images**: pods restart offline only from images that containerd holds. A pod with `imagePullPolicy: Always`
  does not (Q8).
- **Not covered**: new pods cannot be scheduled while offline; the scheduler is on core.
- **Tests** of an outage on CI's clusters, and with a simulated clock past the expiry dates of D7.

## Capabilities

### New Capabilities

- `2k8s-edge/disconnected-operation`: what an edge node does, and does not do, without
  the core, and what ends it.

### Modified Capabilities

None.

## Impact

- `internal/kubeapi/cache`, `internal/kubeapi/satoken`: JWKS cache, offline token validation, TokenRequest replay, cold
  start, reported pod statuses.
- `internal/controller/autonomy` in `2k8s-hub`; RBAC `pods` get, list, watch, patch, and a policy that keeps their images.
- `deploy/edge/cni.yaml`; `deploy/node/rbac.yaml`: nodes may read the keys of ServiceAccount tokens.
