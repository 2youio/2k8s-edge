# Tasks

## 1. Before starting

- [ ] 1.1 For each client: can its tests run with in-cluster configuration? If they only read a kubeconfig, the entry makes one for `kubernetes.default` with the pod's token and CA

## 2. The clients' own tests

- [ ] 2.1 Python
- [ ] 2.2 Java, `kubernetes-client`
- [ ] 2.3 Java, `fabric8`
- [ ] 2.4 Rust, `kube-rs`
- [ ] 2.5 Go: the examples of `client-go`

## 3. The outage

- [ ] 3.1 A program per client: informer, start while offline, leader election; the same output, so that one script checks all
- [ ] 3.2 Each goes through the outage test

## 4. What they find

- [ ] 4.1 Each failure becomes a fix with a test of `2k8s-kube-api`, a case of `tests/apidiff`, or an exception
- [ ] 4.2 `docs/apps.md`: the clients and their versions
