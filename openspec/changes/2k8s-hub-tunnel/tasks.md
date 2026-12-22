# Tasks

## 1. Checks first

- [ ] 1.1 On core-dev, a TokenReview of a bootstrap token (`kube-system/bootstrap-token-*`) is accepted by MicroK8s's apiserver; record the answer in design.md
- [ ] 1.2 The NLB forwards a new TCP listener to a `hostNetwork` port on every core node, health-checked per node; record the port (Q3 of the reference)

## 2. 2k8s-hub

- [ ] 2.1 Go module (this repository) with `2k8s-hub` and `2k8s-kube-api` commands, Makefile and Dockerfile as the other `ke/` images
- [ ] 2.2 Tunnel listener: TLS, WebSocket upgrade, yamux, client certificate or bootstrap token
- [ ] 2.3 Stream routing: `apiserver` target only, byte copy, refusal metric
- [ ] 2.4 Peer registry (T3): peers from the headless Service, claim/release messages, full sync on join, later connect wins
- [ ] 2.5 Peer forwarding of streams to the holder
- [ ] 2.6 Graceful stop (T4): health check off, tunnels closed over 60 s
- [ ] 2.7 Metrics and alerts in `ke/prometheus`
- [ ] 2.9 `EdgeConnected` condition, debounced 30 s, written by the holder
- [ ] 2.8 Unit tests: authentication, refusal, two claims, peer forwarding, graceful stop (no cluster)

## 3. 2k8s-kube-api, pass-through

- [ ] 3.1 Local listener on `127.0.0.1:10550`, tunnel client with jittered backoff, keepalive, `HTTPS_PROXY`
- [ ] 3.2 Forward each local connection as an `apiserver` stream

## 4. Installer and NLB

- [ ] 4.1 DaemonSet, headless peer Service, RBAC (`nodes get` and `list` included), CA and serving certificate in `ke/install`, applied by the core install
- [ ] 4.2 NLB listener, health check and the security group rule on the edge prefix list; `docs/secure-edge.md`
- [ ] 4.3 `2k8s-hub` image on GHCR (D15), pinned by digest in the DaemonSet; the 2k8s build takes it from there

## 5. Live check on dev

- [ ] 5.1 A test VM behind NAT with the pass-through binary and a ServiceAccount token: `kubectl get nodes` through the tunnel; the audit log shows the ServiceAccount
- [ ] 5.2 Kill the holding hub: the edge is back within 40 s; roll the DaemonSet: no edge without a tunnel for more than 60 s

## 6. Capacity (simulated edges, in S10's harness once it exists; a first cut here)

- [ ] 6.1 1000 simulated tunnels from pods on a load VM: memory per tunnel, CPU, rolling upgrade
