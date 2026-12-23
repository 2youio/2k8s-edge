# Tasks

## 1. Checks first

- [x] 1.1 On a cluster: a token that the node sees for the first time offline is accepted (its keys are read as the node, by `deploy/node/rbac.yaml`; `tests/cluster/outage.sh`, passed on a build host with kind 1.37; in CI it is the job "kind 1.37, outage", which has not run yet)
- [x] 1.2 On CI's clusters: pods of the pod network get addresses from `host-local` offline, after a restart of the host
- [x] 1.3 On CI's clusters: a default token's `exp` is far away while its TokenRequest status says 1 hour (after an offline restart of the host its pods get their tokens again, which are given out only with more than 1 hour left)

## 2. 2k8s-kube-api

- [x] 2.1 JWKS cache, refreshed online; offline token validation; map to the ServiceAccount's cache
- [x] 2.2 TokenRequest replay for the kubelet, decided by the token's `exp`, not the status
- [x] 2.3 Unit tests of replay: default token with a passed status expiry and a far `exp` is replayed; `exp` under 1 hour gets `503`; another pod UID, ServiceAccount or audience gets no token
- [x] 2.4 Cold start from disk without the tunnel
- [x] 2.5 `503` with `Retry-After` for writes offline
- [x] 2.6 No expiry by age while offline (cache, discovery, tokens); a metric of the kubelet certificate's expiry
- [x] 2.7 Pod statuses that the kubelet could not deliver, shown to the node's clients (O4); unit tests for each scenario
- [x] 2.8 A CNI config with addresses from the node's podCIDR and no call to the API (`deploy/edge/cni.yaml`)

## 3. 2k8s-hub

- [x] 3.1 Autonomy controller: tolerations for pods bound to edge nodes, per-node length, opt-out
- [x] 3.2 RBAC for 3.1; RBAC cannot limit a patch of pods to tolerations, so an admission policy keeps their images (`deploy/hub/policy.yaml`)

## 4. Tests of outages

- [x] 4.1 With a simulated clock: 1 hour to 60 days with restarts, the reconnect, and 366 days, when tokens have expired (`TestLongOffline`)
- [x] 4.2 On CI's clusters, in an outage of a few minutes: a container that dies, restarts of the node's services and of its host; reads, DNS, the Service and in-cluster config work; after it the same pods, `exec` and `logs`
- [x] 4.3 On a cluster: an outage long enough for an eviction, more than 5 minutes after the node is `NotReady`, after which no pod was replaced (`tests/cluster/outage.sh`, passed on a build host with kind 1.37; in CI it is the job "kind 1.37, outage", which has not run yet)
- [x] 4.4 On a cluster: a node whose kubelet certificate has expired comes back with a new token, and its pods were not restarted (`tests/cluster/outage.sh`, passed on a build host with kind 1.37; in CI it is the job "kind 1.37, outage", which has not run yet)
