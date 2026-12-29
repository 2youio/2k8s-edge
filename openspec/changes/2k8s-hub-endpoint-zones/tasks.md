# Tasks

## 1. Before starting

- [x] 1.1 kind 1.34 and 1.37: change a node's zone with a running pod. See that the endpoint keeps the old one, and gets the new one after an annotation on the Service.
  Seen in both: the old one 45 s after the label, the new one 3 s after the annotation

## 2. The controller

- [x] 2.1 `internal/controller/endpointzone`: wake at a zone change of a 2k8s-edge node, when a node becomes one, and at the start; changes within 5 s share one look
- [x] 2.2 The look: slices in pages, compared with the Nodes in the cache; only the names of Services kept
- [x] 2.3 The annotation, at most 10 patches per second; a Service that is gone is skipped
- [x] 2.4 Again after 10 s, 20 s and so on; after 6 tries the event on the node
- [x] 2.5 Without the rights: one log line, the other controllers go on

## 3. Rights

- [x] 3.1 `deploy/hub/rbac.yaml`: list EndpointSlices, patch Services; `TestRBAC` passes
- [x] 3.2 `deploy/hub/policy.yaml`: the policy, with a test against a real apiserver for each kind of refused change

## 4. Tests

- [x] 4.1 Unit tests for each scenario
- [x] 4.2 `tests/cluster/run.sh --sites`, step "two nodes in one site": without the restart of the DaemonSet; the pods have the same UIDs after it
- [x] 4.3 The same: a node leaves its site for another. Seen: each within 8 s, the pods with the same UIDs
- [x] 4.4 The number of patches and the hub's memory for a look at 1000 nodes with 20 DaemonSet Services, with a fake client; into the design

## 5. Docs

- [x] 5.1 `README.md` and `docs/install.md`: no restart of pods after a change of the site, except for KubeEdge nodes
- [x] 5.2 D6 in `openspec/reference/2k8s-edge/README.md`: who corrects the zone
