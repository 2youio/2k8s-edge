# Tasks

## 1. Inventory

- [x] 1.1 Every assumption about MicroK8s, Calico or 2k8s in code, manifests and docs; what each becomes
- [x] 1.2 For kubeadm, k3s and MicroK8s: apiserver address and flags, kubelet client signer, bootstrap tokens, kubelet CA, host paths, what the apiserver prefers of a Node's addresses

## 2. Kubelet access without flags

- [x] 2.1 Compare the ways to do it (redirect on the control plane's host, node addresses the hub holds, a port per node) by what they need of the cluster and what they break (NodePorts, CNI, a Node's `InternalIP`); choose, with reasons
- [x] 2.2 One shared port in place of the egress selector and the virtual addresses; the redirect after kube-proxy's, IPv6 too
- [x] 2.3 Two nodes with one address: refused, event, condition; the time in which the hub's watch is behind
- [ ] 2.4 Not built, an option: a port of its own per node, see design.md

## 3. Cluster checks and settings

- [x] 3.1 Distribution defaults out of the code; one manifest; the apiservers from the EndpointSlice
- [x] 3.2 Checks at the start, as events and conditions; metrics

## 4. Install

- [x] 4.1 Manifests per release; certificates without 2k8s
- [x] 4.2 `docs/`: requirements of a cluster and of a CNI, install, first edge node, removal

## 5. Tests

- [x] 5.1 Unit tests for each scenario that needs no cluster
- [x] 5.2 CI on kind and k3s, four Kubernetes versions, an edge behind NAT; logs kept on failure
- [x] 5.3 The `quick` profile of S13 on the kind cluster
- [x] 5.4 Kubernetes 1.34 too, on kind, k3s and MicroK8s
- [x] 5.5 The shared port on kind, k3s and MicroK8s; two nodes with one address

## Verified on real clusters

CI run 51142913196, commit 2d6274f, kind and k3s with Kubernetes 1.34 to 1.37 and MicroK8s 1.34, all with the shared port and
one manifest:

- [x] Install, join, a pod, a Service, `exec`, `logs -f`, `port-forward`, the hub's checks, the outage, reconnect, removal
- [x] In an outage: a restart of the edge's host, after which the Service on the node answers
- [x] Two sites and a node in none (kind 1.37)
- [x] Two nodes with one address: both refused with condition and event, and the one left works again (kind 1.37)

The runs below are from before the shared port: exec, logs and port-forward went through the egress selector or virtual addresses.

CI run 51097352407, commit 44e8bac, kind and k3s with Kubernetes 1.35, 1.36 and 1.37:

- [x] Install, join behind a proxy, a pod, a Service, `exec`, `logs -f`, `port-forward`, the hub's checks
- [x] Reads, DNS and the Service in a short outage with restarted node services; reconnect; removal
- [x] The conformance profile `quick` on kind 1.37: 9 passed, 0 failed

CI run 51101894609, commit 25706ad, the same and MicroK8s 1.35:

- [x] A restart of the kubelet leaves the containers as they were, connected and in an outage
- [x] In an outage: a container that dies comes back

Not verified on a cluster: IPv6 addresses, a watch that is behind and a cluster without a signer (unit tests only); metrics-server
through the shared port; the rule beside Cilium, Calico's eBPF mode, and kube-proxy with IPVS or nftables.
