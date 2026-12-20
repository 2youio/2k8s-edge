# Tasks

## 1. Checks first

- [ ] 1.1 On dev: partition a KubeEdge node for 10 minutes; record whether its Deployment pods are evicted (D7's [?])
- [ ] 1.2 `/openid/v1/jwks` is readable by edge ServiceAccounts on MicroK8s
- [ ] 1.3 On a test node: Calico CNI with `host-local` on `podCIDR` and `USE_POD_CIDR` routes over VXLAN between nodes of a site; whether CNI ADD fails when its pod annotation patch fails

## 2. 2k8s-kube-api

- [ ] 2.1 JWKS cache, refreshed online; offline token validation; map to the ServiceAccount's cache
- [ ] 2.2 TokenRequest replay for the kubelet
- [ ] 2.3 Cold start from disk without the tunnel
- [ ] 2.4 `503` with `Retry-After` for writes offline; the Calico annotation exception if 1.3 needs it
- [ ] 2.5 `calico-node-2k8s-edge` DaemonSet and its `host-local` CNI config

## 3. 2k8s-hub

- [ ] 3.1 Autonomy controller: tolerations for pods bound to edge nodes, per-node length, opt-out
- [ ] 3.2 RBAC limited to what 3.1 needs

## 4. Acceptance suite

- [ ] 4.1 24-hour partition scenario, all invariants checked at 1 h, 12 h, 24 h and after reconnect
- [ ] 4.2 The same with a reboot at 20 h: every pod back, pod-network pods included
