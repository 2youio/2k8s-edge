# Tasks

## 1. API

- [x] 1.1 CRDs `EdgeNodeUpgrade` and `Site` (`edge.2you.io/v1alpha1`) with OpenAPI schema and CEL validation; generated clients
- [x] 1.2 ConfigMap `2k8s-edge/kubelet-config`, in the release's manifest from `deploy/node/kubelet-config.yaml`

## 2. 2k8s-hub controllers

- [x] 2.1 Upgrade controller: groups, concurrency, cordon/drain/uncordon, target annotation, status counts and failures
- [x] 2.1a Last group of unselected nodes, first group wins, `Invalid` before any node, `spec.nodes`, unowned pods, `2you.io/upgrade-cordon`, operator cordons kept, not-Ready with a tunnel upgraded without a drain, no tunnel pending
- [x] 2.1b `spec.stop`; one active `EdgeNodeUpgrade` per node; `2you.io/version` set on success
- [x] 2.1c `spec.evictApplications` and `spec.settleTime`: the pods of DaemonSets off the node, and back before the next one
- [x] 2.2 `Site` status controller; `Site` objects created for every site label in use
- [x] 2.3 Autonomy (S7) reads the `Site` value when the node has no label
- [x] 2.4 PodCIDR allocation from `Site` ranges; default edge range for nodes in no site

## 3. Node agent in 2k8s-kube-api

- [x] 3.1 Download from GitHub releases (D15) with a time limit and `HTTPS_PROXY`, check against `edge-artifacts`, install, restart, report version and condition
- [x] 3.1a Release workflows: `2k8s-kube-api` for amd64 and arm64, the upstream kubelet unchanged in `kubelet-<version>` with its signature checked, SHA-256 sums, the images to GHCR; the manifests name the hub's by digest, `2k8s-edge-convert-image.txt` the other
- [x] 3.1b ConfigMap `2k8s-edge/edge-artifacts`: its format (`docs/releases.md`), readable by the nodes
- [ ] 3.1c The first release: the workflows have run only as far as `test.yaml` builds the same files
- [x] 3.2 Rollback after 5 minutes unhealthy
- [x] 3.3 Apply `kubelet-config` and Node label changes

## 4. On a cluster

- [x] 4.1 CI (kind 1.37, upgrade): a node gets a new `2k8s-kube-api` with no ssh; a version that does not start is rolled back and reported; no container changes. Downloads come from a mirror
- [ ] 4.2 A new kubelet version, a changed `kubelet-config`, and two groups of nodes of which one stops at a failure
