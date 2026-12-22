# Tasks

## 1. Checks first

- [ ] 1.1 metrics-server on a control plane host (`hostNetwork`, `--kubelet-use-node-status-port`), or through `--kubelet-proxy-listen` with `HTTPS_PROXY`

## 2. 2k8s-hub

- [x] 2.1 `2k8s-hub redirect`: one nftables rule for the shared port, IPv4 and IPv6, after kube-proxy's, gone with its process
- [x] 2.2 Lookup of the node by the address dialled; two nodes with one address refused, with event and condition
- [x] 2.3 A new connection waits until the watch is up to date; open ones end when their address goes to another node
- [x] 2.4 `kubelet` stream type; peer forwarding as for S1
- [x] 2.5 Metrics by target class (edge tunnel, direct), refusals, open streams

## 3. 2k8s-kube-api

- [x] 3.1 Splice `kubelet` streams to 127.0.0.1 at the port in the kubelet's config

## 4. Core installer

- [ ] 4.1 Take the egress selector file and `--kubelet-preferred-address-types` with `Hostname` first out again
- [ ] 4.2 metrics-server for 2k8s-edge nodes

## 5. Live tests (`ke/tests`)

- [ ] 5.1 exec, logs -f, attach, port-forward (100 MiB, two connections), top, on a 2k8s-edge node behind NAT
- [ ] 5.2 The same commands on a KubeEdge node in the same cluster still work
