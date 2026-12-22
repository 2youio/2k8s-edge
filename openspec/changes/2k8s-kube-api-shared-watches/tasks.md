# Tasks

Not scheduled: see the proposal for what would start it.

## 1. Before starting

- [ ] 1.1 On a real edge node, list the upstream watches by resource, identity and selector; compute what sharing would save in watches and in bytes over the tunnel. Stop here if it is little
- [ ] 1.2 Check that a pod's token and a kubelet's certificate may create a `SelfSubjectAccessReview` on kubeadm, k3s and MicroK8s
- [ ] 1.3 Write the delta for `2k8s-edge/kube-api-cache`: the exception for listed resources in its requirements on identity

## 2. Configuration

- [ ] 2.1 ConfigMap `2k8s-edge/kube-api-config`: parse, check entries, refuse `secrets`; reload on change; the nodes' Role names it
- [ ] 2.2 Metrics: shared watches, clients per shared watch, refused entries

## 3. Sharing

- [ ] 3.1 Access reviews with the client's credentials, kept for 5 minutes and stored for offline use
- [ ] 3.2 Shared set per listed resource in the store, apart from the per-identity ones
- [ ] 3.3 Shared upstream watch: choice of the holder, move to another with resume, fall back to a watch per identity
- [ ] 3.4 Local watches with selectors: `ADDED` and `DELETED` as an object enters and leaves a selector
- [ ] 3.5 Reads by `resourceVersion` as in design W4; a resource listed or taken off while watched

## 4. Tests

- [ ] 4.1 Unit tests for each scenario of the spec
- [ ] 4.2 A test that runs random grants, revocations and reads with sharing on, and checks that no client ever gets an object the apiserver would refuse it

## 5. Live checks and docs

- [ ] 5.1 S10's harness with sharing on and off: watches, apiserver memory, tunnel bytes, `2k8s-kube-api` memory
- [ ] 5.2 Document which resources to list, and which not to
