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
  last token issued for the same pod UID, ServiceAccount and audience while its own `exp` is more
  than 1 hour away. With 48-hour tokens refreshed every 24 hours (`edge-node/offline-tokens`) that
  covers 24 hours. For default tokens (tenant pods) `status.expirationTimestamp` says 1 hour, but
  the apiserver extends `exp` to a year [v: Kubernetes v1.38.0 source,
  `pkg/registry/core/serviceaccount/storage/token.go:282-300`;
  `--service-account-extend-token-expiration` is on by default, and MicroK8s' default arguments do
  not set it], so the rule reads `exp`; going by the status, no such pod would start after an
  offline reboot. Not yet seen on a cluster (task 1.4). The kubelet returns a fetched token
  without checking its expiry [v: `GetServiceAccountToken`, `pkg/kubelet/token/token_manager.go`].
  Tokens with a short custom audience or lifetime are not extended: their pods may not start.
- **Start offline**: `2k8s-kube-api` starts and serves from its disk cache without the tunnel, so
  the kubelet and the platform DaemonSets come back after a reboot.
- **Writes offline** are refused with `503` and `Retry-After`; the kubelet retries pod and node
  status after reconnect. Nothing is queued.
- **No eviction for 24 hours (node autonomy)**: a controller in 2k8s-hub adds
  `node.kubernetes.io/unreachable` and `node.kubernetes.io/not-ready` `NoExecute` tolerations of
  86400 s to every pod bound to an edge node that has fewer, unless the pod opts out. The length
  per node comes from the label `edge.2you.io/autonomy-seconds` (default 86400).
- **Pods restart offline, pod network included** (D7, Q6). On 2k8s-edge nodes Calico CNI uses
  `host-local` IPAM on `Node.spec.podCIDR`, so a new sandbox gets an address with no API write.
  The edge did this before KEDEV-875. The podCIDR comes from the node's `Site` range (S8), so
  addresses stay per site. A second DaemonSet, `calico-node-2k8s-edge`, runs on 2k8s-edge nodes
  with `USE_POD_CIDR`. `calico-node-edge` stays on KubeEdge nodes until S9 is done.
- **One write allowed offline, if needed**: Calico CNI patches the pod's
  `cni.projectcalico.org/podIP` annotation. If CNI ADD fails when that patch fails, then while
  offline `2k8s-kube-api` answers that one patch from the cache, and sends it upstream on reconnect
  [?: task 1.3].
- **Images**: pods restart offline only from images containerd holds. Platform pods use
  `IfNotPresent`. Tenant pods with `Always` are a listed limit (Q8).
- **Not covered**: new pods cannot be scheduled while offline; the scheduler is on core.
- **A 24-hour outage test** in the acceptance suite.

## Capabilities

### New Capabilities

- `2k8s-edge/disconnected-operation`: what an edge node does, and does not do, for 24 hours without
  the core.

### Modified Capabilities

None until S9 moves `edge-node/offline-tokens` onto it.

## Impact

- `ke/2k8s-edge/kube-api`: JWKS cache, offline token validation, TokenRequest replay, cold start.
- Calico on 2k8s-edge nodes: `calico-node-2k8s-edge` and its CNI config with `host-local`; the
  `site-local/cluster-install` pools stay for KubeEdge nodes.
- `ke/2k8s-edge/hub`: the autonomy controller; RBAC `pods patch` (tolerations only), `nodes get`.
- Acceptance suite: a 24-hour partition scenario (D6 at 24 h), with and without a reboot.
