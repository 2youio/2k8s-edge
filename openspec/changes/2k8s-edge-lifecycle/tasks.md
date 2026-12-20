# Tasks

## 1. API

- [ ] 1.1 CRDs `EdgeNodeUpgrade` and `Site` (`edge.2you.io/v1alpha1`) with OpenAPI schema and CEL validation; generated clients
- [ ] 1.2 ConfigMap `2k8s-edge/kubelet-config`, rendered by the core install from the build

## 2. 2k8s-hub controllers

- [ ] 2.1 Upgrade controller: groups, concurrency, cordon/drain/uncordon, target annotation, status counts and failures
- [ ] 2.2 `Site` status controller; `Site` objects created for every site label in use
- [ ] 2.3 Autonomy (S7) reads the `Site` value when the node has no label
- [ ] 2.4 PodCIDR allocation from `Site` ranges; default edge range for nodes in no site

## 3. Node agent in 2k8s-kube-api

- [ ] 3.1 Fetch through the tunnel, digest check, install, restart, report version and condition
- [ ] 3.2 Rollback after 5 minutes unhealthy
- [ ] 3.3 Apply `kubelet-config` and Node label changes

## 4. Callers

- [ ] 4.1 Edge node installer reduced to bootstrap
- [ ] 4.2 Tekton `upgrade-cluster`/`upgrade-hosts` and the provisioning API upgrade edge nodes through `EdgeNodeUpgrade`
- [ ] 4.3 Deltas for `edge-node/kubectl-managed` and `edge-node/node-upgrade`

## 5. Live check on dev

- [ ] 5.1 Upgrade two groups of 2k8s-edge nodes with no ssh; one node made to fail rolls back and stops its group
