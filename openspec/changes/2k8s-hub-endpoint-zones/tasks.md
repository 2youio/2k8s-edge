# Tasks

## 1. Before starting

- [ ] 1.1 kind 1.34 and 1.37: change a node's zone with a running pod. See that the endpoint keeps the old one, and gets the new one after an annotation on the Service

## 2. The controller

- [ ] 2.1 `internal/controller/endpointzone`: wake at a zone change of a 2k8s-edge node, when a node becomes one, and at the start; changes within 5 s share one look
- [ ] 2.2 The look: slices in pages, compared with the Nodes in the cache; only the names of Services kept
- [ ] 2.3 The annotation, at most 10 patches per second; a Service that is gone is skipped
- [ ] 2.4 Again after 10 s, 20 s and so on; after 10 minutes the event on the node
- [ ] 2.5 Without the rights: one log line, the other controllers go on

## 3. Rights

- [ ] 3.1 `deploy/hub/rbac.yaml`: list EndpointSlices, patch Services; `TestRBAC` passes
- [ ] 3.2 `deploy/hub/policy.yaml`: the policy, with a test against a real apiserver for each kind of refused change

## 4. Tests

- [ ] 4.1 Unit tests for each scenario
- [ ] 4.2 `tests/cluster/run.sh --sites`, step "two nodes in one site": without the restart of the DaemonSet; the pods have the same UIDs after it
- [ ] 4.3 The same: a node leaves its site for another
- [ ] 4.4 The number of patches and the hub's memory for a look at 1000 nodes with 20 DaemonSet Services, with a fake client; into the design

## 5. Docs

- [ ] 5.1 `README.md` and `docs/install.md`: no restart of pods after a change of the site, except for KubeEdge nodes
- [ ] 5.2 D6 in `openspec/reference/2k8s-edge/README.md`: who corrects the zone
