# Tasks

## 1. API

- [ ] 1.1 CRDs `EdgeNodeUpgrade` and `Site` (`edge.2you.io/v1alpha1`) with OpenAPI schema and CEL validation; generated clients
- [ ] 1.2 ConfigMap `2k8s-edge/kubelet-config`, rendered by the core install from the build

## 2. 2k8s-hub controllers

- [ ] 2.1 Upgrade controller: groups, concurrency, cordon/drain/uncordon, target annotation, status counts and failures
- [ ] 2.1a The rules of `edge-node/node-upgrade`: last group of unselected nodes, first group wins, `Invalid` before any node, `spec.nodes`, unowned pods, `2you.io/upgrade-cordon`, operator cordons kept, not-Ready with a tunnel upgraded without a drain, no tunnel pending
- [ ] 2.1b `spec.stop`; one active `EdgeNodeUpgrade` per node; `2you.io/version` set on success
- [ ] 2.2 `Site` status controller; `Site` objects created for every site label in use
- [ ] 2.3 Autonomy (S7) reads the `Site` value when the node has no label
- [ ] 2.4 PodCIDR allocation from `Site` ranges; default edge range for nodes in no site

## 3. Node agent in 2k8s-kube-api

- [ ] 3.1 Download from GitHub releases (D15) with a time limit and `HTTPS_PROXY`, check against `edge-artifacts`, install, restart, report version and condition
- [ ] 3.1a Release workflow: `2k8s-kube-api` for amd64 and arm64, the upstream kubelet unchanged in `kubelet-<version>`, SHA-256 sums for the build; the `2k8s-hub` image to GHCR
- [ ] 3.1b ConfigMap `2k8s-edge/edge-artifacts` written by the core install, readable by the nodes
- [ ] 3.2 Rollback after 5 minutes unhealthy
- [ ] 3.3 Apply `kubelet-config` and Node label changes

## 4. Callers

- [ ] 4.1 Edge node installer reduced to bootstrap
- [ ] 4.2 Tekton `upgrade-cluster`/`upgrade-hosts` and the provisioning API upgrade edge nodes through `EdgeNodeUpgrade` (2k8s side): groups and drain timeout from the cluster's `upgrade` settings, named nodes for pool and host upgrades, wait for `Complete`, `spec.stop` in `finally`
- [ ] 4.2a Results by host to `/webhook/nodes` from the status and `2you.io/version` (2k8s side)
- [ ] 4.2b Mixed clusters: KubeEdge nodes through `upgrade-edge-node`, 2k8s-edge nodes through `EdgeNodeUpgrade` (2k8s side)
- [ ] 4.2c Decide the host repair of a node with no tunnel: installer over ssh, or failed
- [ ] 4.3 Deltas for `edge-node/kubectl-managed` and `edge-node/node-upgrade`

## 5. Live check on dev

- [ ] 5.1 Upgrade two groups of 2k8s-edge nodes with no ssh; one node made to fail rolls back and stops its group
- [ ] 5.2 From the console: cluster upgrade with groups, pool upgrade, cancel mid-run; results by host and node versions shown as for KubeEdge nodes
