# Tasks

## 1. Checks first

- [ ] 1.1 From the apiserver's source: what it asks the egress selector for with webhooks, aggregated APIs, and pod and Service proxies; with and without `--enable-aggregator-routing`
- [ ] 1.2 The same without an egress selector (S14's way): how these connections leave the control plane's host
- [x] 1.3 What client-go's in-cluster config, and other common clients, check of the certificate; which CA signers of kubeadm, k3s, MicroK8s and EKS use

## 2. Core to pods

- [ ] 2.1 Hub: target to node (A1), choice of an endpoint, `pod` stream, setting to turn it on, metrics
- [ ] 2.2 Edge: connect to pods of this node only (A2)
- [ ] 2.3 The way without apiserver flags, on top of S14

## 3. kubernetes.default

- [x] 3.1a A CA of each node, added to `ca.crt`: built, failed a conformance test, removed (B1)
- [x] 3.1b A certificate signed by the cluster: request, approval, setting of the signer, renewal, check of the cluster
- [x] 3.2 Listener that pods can reach and the site's network cannot (B2)
- [x] 3.3 Rewrite in the view: endpoints of `default/kubernetes`

## 4. Tests

- [x] 4.1a Unit and in-process tests for each scenario of section 3
- [ ] 4.1b The same for section 2
- [x] 4.2a On S14's CI clusters: in-cluster config online, in the outage and after it (passed with the nodes' own CAs)
- [ ] 4.2c The same with the certificate of the cluster (not run yet), and the conformance profile `quick`
- [ ] 4.2b A webhook on an edge, a pod proxy
- [x] 4.3a Remove S13's exceptions that section 3 closes
- [ ] 4.3b Those that section 2 closes; run all of them
