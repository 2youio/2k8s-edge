# Tasks

## 1. Inventory

- [x] 1.1 Every assumption about MicroK8s, Calico or 2k8s in code, manifests and docs; what each becomes
- [x] 1.2 For kubeadm, k3s and MicroK8s: apiserver address and flags, kubelet client signer, bootstrap tokens, kubelet CA, host paths, what the apiserver prefers of a Node's addresses

## 2. Kubelet access without flags

- [x] 2.1 Compare the ways to do it (redirect on the control plane's host, node addresses the hub holds, a port per node) by what they need of the cluster and what they break (NodePorts, CNI, a Node's `InternalIP`); choose, with reasons
- [x] 2.2 Allocation of the virtual addresses, the kubelet's side on the edge, the hub's side on the host, clean-up

## 3. Cluster checks and settings

- [x] 3.1 Distribution defaults out of the code; presets for kubeadm, k3s, MicroK8s
- [x] 3.2 Checks at the start, as events and conditions; metrics

## 4. Install

- [x] 4.1 Manifests per release, with the presets; certificates without 2k8s
- [x] 4.2 `docs/`: requirements of a cluster and of a CNI, install, first edge node, removal

## 5. Tests

- [x] 5.1 Unit tests for each scenario that needs no cluster
- [x] 5.2 CI on kind and k3s, three Kubernetes versions, an edge behind NAT; logs kept on failure
- [x] 5.3 The `quick` profile of S13 on the kind cluster
- [ ] 5.4 Kubernetes 1.34 too, on kind, k3s and MicroK8s: written, not run yet

## Verified on real clusters

CI run 51097352407, commit 44e8bac, kind and k3s with Kubernetes 1.35, 1.36 and 1.37:

- [x] Install, join behind a proxy, a pod, a Service, `exec`, `logs -f`, `port-forward`, the hub's checks
- [x] Reads, DNS and the Service in a short outage with restarted node services; reconnect; removal
- [x] The conformance profile `quick` on kind 1.37: 9 passed, 0 failed

CI run 51101894609, commit 25706ad, the same and MicroK8s 1.35:

- [x] A restart of the kubelet leaves the containers as they were, connected and in an outage
- [x] In an outage: a container that dies comes back

Not passed or not reached yet:

- [ ] In an outage: a restart of the edge's host. Services on the node were dead after it; see O4 of `2k8s-kube-api-offline`
- [ ] Two sites and a node in none
- [ ] MicroK8s to the end, in a job that may fail

Unit tests only: two edge nodes with the same real address, a cluster without a signer.
