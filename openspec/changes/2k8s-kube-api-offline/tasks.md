# Tasks

## 1. Checks first

- [ ] 1.1 On dev: partition a KubeEdge node for 10 minutes; record whether its Deployment pods are evicted (D7's [?])
- [ ] 1.2 `/openid/v1/jwks` is readable by edge ServiceAccounts on MicroK8s
- [ ] 1.3 On a test node: Calico CNI with `host-local` on `podCIDR` and `USE_POD_CIDR` routes over VXLAN between nodes of a site; whether CNI ADD fails when its pod annotation patch fails
- [ ] 1.4 On MicroK8s: a default pod token's `exp` is about a year away while its TokenRequest status says 1 hour

## 2. 2k8s-kube-api

- [ ] 2.1 JWKS cache, refreshed online; offline token validation; map to the ServiceAccount's cache
- [ ] 2.2 TokenRequest replay for the kubelet, decided by the token's `exp`, not the status
- [ ] 2.2a Unit tests of replay: default token with a passed status expiry and a far `exp` is replayed; `exp` under 1 hour gets `503`; another pod UID, ServiceAccount or audience gets no token
- [ ] 2.3 Cold start from disk without the tunnel
- [ ] 2.4 `503` with `Retry-After` for writes offline; the Calico annotation exception if 1.3 needs it
- [ ] 2.5 `calico-node-2k8s-edge` DaemonSet and its `host-local` CNI config
- [ ] 2.6 No expiry by age while offline (cache, discovery, tokens); a metric of the kubelet certificate's expiry; whether an expired kubelet certificate can still be accepted locally
- [x] 2.7 Pod statuses that the kubelet could not deliver, shown to the node's clients (O4); unit tests for each scenario
- [x] 2.8 On the CI clusters: a Service answers after the edge's host has restarted offline

## 3. 2k8s-hub

- [ ] 3.1 Autonomy controller: tolerations for pods bound to edge nodes, per-node length, opt-out
- [ ] 3.2 RBAC limited to what 3.1 needs

## 4. Acceptance suite

- [ ] 4.1 Long partition scenario (a day), all invariants checked at 1 h, 12 h, 24 h and after reconnect
- [ ] 4.2 The same with a reboot at 20 h: every pod back, pod-network pods and a tenant pod with the default token included; that pod's cached reads answered
