# Tasks

## 1. Checks first

- [x] 1.1 A TokenReview accepts a node's bootstrap token on kubeadm, k3s and MicroK8s (each join in CI opens its first tunnel with one)

## 2. 2k8s-hub

- [x] 2.1 Go module with the commands `2k8s-hub` and `2k8s-kube-api`, `hack/build.sh` and Dockerfile
- [x] 2.2 Tunnel listener: TLS, WebSocket upgrade, yamux, client certificate or bootstrap token
- [x] 2.3 Stream routing: `apiserver` target only, byte copy, refusal metric
- [x] 2.4 Peer registry (T3): peers from the headless Service, claim/release messages, full sync on join, later connect wins
- [x] 2.5 Peer forwarding of streams to the holder
- [x] 2.6 Graceful stop (T4): not ready, tunnels closed over 60 s
- [x] 2.7 Metrics (`internal/hub/metrics.go`)
- [x] 2.8 Unit tests: authentication, refusal, two claims, peer forwarding, graceful stop (no cluster)
- [x] 2.9 `EdgeConnected` condition, debounced 30 s, written by the holder
- [x] 2.10 The hubs' CA and certificates (T6)

## 3. The edge's end

- [x] 3.1 Tunnel client with jittered backoff, keepalive, `HTTPS_PROXY`
- [x] 3.2 Requests of the node's clients go to the apiserver as `apiserver` streams

## 4. Manifests

- [x] 4.1 `deploy/hub`: DaemonSet, headless peer Service, RBAC (`TestRBAC` fails on a missing or an unused rule)

## 5. On a cluster

- [x] 5.1 An edge behind a proxy that is its only way to the core: a pod asks the apiserver who it is, and is its own ServiceAccount (`run.sh`, "pods reach their node's API")
- [x] 5.2 After an outage with vanishing packets the tunnel is back (`run.sh`, "reconnect")
- [x] 5.3 Several control plane nodes: kill the holding hub, and the edge is back within 40 s; roll the DaemonSet, and no edge is without a tunnel for more than 60 s (CI, hubs)
