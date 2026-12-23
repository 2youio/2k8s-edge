# Tasks

## 1. Checks first

- [x] 1.1 From the apiserver's source: what it dials for webhooks, aggregated APIs, and pod and Service proxies; with and without `--enable-aggregator-routing`
- [x] 1.2 In network namespaces: how these connections can get to the hub after kube-proxy, in its iptables and nftables modes
- [x] 1.3 What client-go's in-cluster config, and other common clients, check of the certificate; which CA signers of kubeadm, k3s, MicroK8s and EKS use

## 2. Core to pods

- [x] 2.1 On the control plane's hosts: mark, route and TPROXY, held by the container `redirect` (`internal/podway`)
- [x] 2.2 Hub: from an address to a node, `pod` stream, setting to turn it on, metrics, check of the cluster
- [x] 2.3 Edge: connect to pods of this node only (A2)

## 3. kubernetes.default

- [x] 3.1a A CA of each node, added to `ca.crt`: built, failed a conformance test, removed (B1)
- [x] 3.1b A certificate signed by the cluster: request, approval, setting of the signer, renewal, check of the cluster
- [x] 3.2 Listener that pods can reach and the site's network cannot (B2)
- [x] 3.3 Rewrite in the view: endpoints of `default/kubernetes`

## 4. Tests

- [x] 4.1a Unit and in-process tests for each scenario of section 3
- [x] 4.1b The same for section 2
- [x] 4.2a On S14's CI clusters: in-cluster config online, in the outage and after it (passed with the nodes' own CAs)
- [x] 4.2c The same with the certificate of the cluster, and the conformance profile `quick`
- [x] 4.2b A webhook, an `APIService` and proxies to a pod on an edge (written in `tests/cluster/run.sh`)
- [x] 4.3a Remove S13's exceptions that section 3 closes
- [x] 4.3b Those that section 2 closes hold only while it is turned off; CI runs with it on
- [x] 4.3c Run all conformance tests (26.12.0-rc1, `docs/conformance.md`)
