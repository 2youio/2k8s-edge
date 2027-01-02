# Tasks

## 1. Before starting

- [x] 1.1 For each client: can its tests run with in-cluster configuration? If they only read a kubeconfig, the entry makes one for `kubernetes.default` with the pod's token and CA
  - Only Python's read a kubeconfig alone: its `suite.sh` makes one. The others run with the configuration of the pod

## 2. The clients' own tests

- [x] 2.1 Python: 51 tests passed, one of them the second time (4.1); one wants the metrics API and skips itself
- [x] 2.2 Java, `kubernetes-client`: 23 tests passed, one is an exception
- [x] 2.3 Java, `fabric8`: 317 tests passed, one is an exception, one is left out
- [x] 2.4 Rust, `kube-rs`: 29 tests passed, three are left out with a reason
- [x] 2.5 Go: the examples of `client-go`: 6 passed; it has no tests against a cluster

## 3. The outage

- [x] 3.1 A program per client: informer, start while offline, leader election; the same output, so that one script checks all: `common/probe.sh`, `probe-smoke.sh`, `probe-core.sh`
- [x] 3.2 Each goes through the outage test: all five passed on v1.37.0, also a brief outage without restarts

## 4. What they find

- [x] 4.1 Each failure becomes a fix with a test of `2k8s-kube-api`, a case of `tests/apidiff`, or an exception
  - Exceptions: a login with a client certificate (D5), a pod of another node in an Endpoints object (D8)
  - A fault of `2k8s-kube-api`, reproduced and not fixed in this change: a watch from before a later list of the same client misses events
- [x] 4.2 `docs/apps.md`: the clients and their versions
