# Tasks

## 1. Checks first

- [x] 1.1 How metrics-server gets to edge kubelets: on a control plane host (`hostNetwork`, `--kubelet-use-node-status-port`), or through `--kubelet-proxy-listen` with `HTTPS_PROXY` (from its source; `docs/requirements.md`)

## 2. 2k8s-hub

- [x] 2.1 `2k8s-hub redirect`: one nftables rule for the shared port, IPv4 and IPv6, after kube-proxy's, gone with its process
- [x] 2.2 Lookup of the node by the address dialled; two nodes with one address refused, with event and condition
- [x] 2.3 A new connection waits until the watch is up to date; open ones end when their address goes to another node
- [x] 2.4 `kubelet` stream type; peer forwarding as for S1
- [x] 2.5 Metrics by target class (edge tunnel, direct), refusals, open streams
- [x] 2.6 `--kubelet-proxy-listen`: an HTTPS proxy to kubelets by node name, for one client certificate

## 3. 2k8s-kube-api

- [x] 3.1 Splice `kubelet` streams to 127.0.0.1 at the port in the kubelet's config

## 4. Tests

- [x] 4.1 Unit tests with a kubelet's streaming server: exec by SPDY and WebSocket, logs, port-forward of 100 MiB in two connections through a peer hub, the proxy
- [x] 4.2 On CI's clusters, on a node behind a proxy: `exec`, `logs -f`, `port-forward`; two nodes with one address (kind 1.37)
- [x] 4.3 On a cluster: `attach`, and `kubectl top` with metrics-server in both of its ways (CI: all jobs, and hubs)
