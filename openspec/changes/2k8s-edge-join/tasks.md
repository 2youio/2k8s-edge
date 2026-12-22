# Tasks

## 1. Checks first

- [ ] 1.1 On core-dev: MicroK8s's apiserver has `--enable-bootstrap-token-auth`, and kube-controller-manager signs `kubernetes.io/kube-apiserver-client-kubelet` CSRs (its `--cluster-signing-*` flags). If not, the installer adds them; record which
- [ ] 1.2 List what kubeadm would need on MicroK8s (`kube-public/cluster-info`, `kubeadm-config`, `kubelet-config`) to confirm D3's "against" column

## 2. Core side

- [ ] 2.1 Bootstrap RBAC and CSR approval: `system:bootstrappers:2k8s-edge` create CSRs, auto-approve new client CSRs from bootstrappers and renewals from nodes; serving CSRs of 2k8s-edge nodes approved by a small controller in 2k8s-hub that checks the node's name and addresses
- [ ] 2.2 Bootstrap token creation per join in the edge-node Tekton task (1 h TTL, off xtrace)

## 3. Edge installer

- [ ] 3.1 The 2k8s-edge install path replaces the KubeEdge one on a 2k8s-edge branch; it installs kubelet, `2k8s-kube-api`, systemd units, kubelet config as in the proposal
- [ ] 3.2 Labels as for KubeEdge nodes plus `capability.2you.io/edge-agent`
- [ ] 3.3 Reset path; node removal deletes CSRs and closes the tunnel
- [ ] 3.4 meta-v2-ghost-check and other KubeEdge-only DaemonSets select `capability.2you.io/edge-agent notin (2k8s-edge)`

## 4. Pipelines

- [ ] 4.1 Tekton edge-node tasks and Jenkins edge-node jobs run the 2k8s-edge join (bootstrap token instead of the KubeEdge token)

## 5. Live check on dev

- [ ] 5.1 A dev cluster built from the 2k8s-edge branch, one EC2 and one OpenShift VM edge: Ready, site-local DaemonSets running, a pod scheduled and serving
- [ ] 5.2 Remove one: nothing left behind
