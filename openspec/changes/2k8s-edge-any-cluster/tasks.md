# Tasks

## 1. Inventory

- [ ] 1.1 Every assumption about MicroK8s, Calico or 2k8s in code, manifests and docs; what each becomes
- [ ] 1.2 For kubeadm, k3s and MicroK8s: apiserver address and flags, kubelet client signer, bootstrap tokens, kubelet CA, host paths, what the apiserver prefers of a Node's addresses

## 2. Kubelet access without flags

- [ ] 2.1 Compare the ways to do it (redirect on the control plane's host, node addresses the hub holds, a port per node) by what they need of the cluster and what they break (NodePorts, CNI, a Node's `InternalIP`); choose, with reasons
- [ ] 2.2 Allocation of the virtual addresses, the kubelet's side on the edge, the hub's side on the host, clean-up

## 3. Cluster checks and settings

- [ ] 3.1 Distribution defaults out of the code; presets for kubeadm, k3s, MicroK8s
- [ ] 3.2 Checks at the start, as events and conditions; metrics

## 4. Install

- [ ] 4.1 Manifests per release, with the presets; certificates without 2k8s
- [ ] 4.2 `docs/`: requirements of a cluster and of a CNI, install, first edge node, removal

## 5. Tests

- [ ] 5.1 Unit tests for each scenario that needs no cluster
- [ ] 5.2 CI on kind and k3s, three Kubernetes versions, an edge behind NAT; logs kept on failure
- [ ] 5.3 The `quick` profile of S13 on the kind cluster
