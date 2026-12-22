# Tasks

## 1. Checks first

- [x] 1.1 What the control plane must have for bootstrap tokens and kubelet certificates on kubeadm, k3s and MicroK8s (`docs/requirements.md`; joins in CI on all three)

## 2. Core side

- [x] 2.1 `deploy/node/bootstrap-rbac.yaml`: `system:bootstrappers:2k8s-edge` create CSRs; new client CSRs of theirs and renewals of nodes approved by RBAC. Serving CSRs of 2k8s-edge nodes approved by a controller in 2k8s-hub that checks the node's name and addresses
- [x] 2.2 How to make a token for one hour and one node (`docs/install.md`)
- [x] 2.3 A deleted Node: tunnel closed, its certificates refused, its CSRs deleted

## 3. Edge host

- [x] 3.1 `join.sh`: kubelet, `2k8s-kube-api`, systemd units, the kubelet's config
- [x] 3.2 Labels and taints; the edge role by 2k8s-hub
- [x] 3.3 `join.sh reset`; joining again with a new token and no reset
- [x] 3.4 A patch that keeps the cluster's own DaemonSets off edge nodes (`deploy/keep-off-edge.yaml`)

## 4. Tests

- [x] 4.1 Unit tests: `deploy/node/node_test.go`, `internal/controller/csr`, `internal/hub/remove_test.go`
- [x] 4.2 On CI's clusters: Ready, its DaemonSets running, a pod scheduled and serving
- [x] 4.3 On CI's clusters: reset and removal

Not verified on a cluster: a rotation of the kubelet's certificate, and a node that joins again after its certificate has
expired (unit tests only; S7 has the second).
