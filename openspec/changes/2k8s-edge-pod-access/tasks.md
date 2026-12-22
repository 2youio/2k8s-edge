# Tasks

## 1. Checks first

- [ ] 1.1 From the apiserver's source: what it asks the egress selector for with webhooks, aggregated APIs, and pod and Service proxies; with and without `--enable-aggregator-routing`
- [ ] 1.2 The same without an egress selector (S14's way): how these connections leave the control plane's host
- [ ] 1.3 What client-go's in-cluster config, and other common clients, check of the certificate; what the kubelet does when the rewritten ConfigMap changes

## 2. Core to pods

- [ ] 2.1 Hub: target to node (A1), choice of an endpoint, `pod` stream, setting to turn it on, metrics
- [ ] 2.2 Edge: connect to pods of this node only (A2)
- [ ] 2.3 The way without apiserver flags, on top of S14

## 3. kubernetes.default

- [ ] 3.1 The node's CA and certificate: made, renewed and replaced without breaking running pods
- [ ] 3.2 Listener that pods can reach and the site's network cannot (B2)
- [ ] 3.3 Rewrites in the view: endpoints of `default/kubernetes`, `ca.crt` of `kube-root-ca.crt` for the kubelet only

## 4. Tests

- [ ] 4.1 Unit and in-process tests for each scenario
- [ ] 4.2 On S14's CI clusters: a webhook on an edge, a pod proxy, in-cluster config online and offline
- [ ] 4.3 Remove S13's exceptions for these tests; run them
