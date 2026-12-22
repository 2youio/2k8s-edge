# Tasks

## 1. API and rights

- [x] 1.1 `spec.hostStep` with CEL rules: immutable, mode `Upgrade` only, `withoutDrain` not with `evictApplications`; the node's label; CRD
- [x] 1.2 `deploy/host-step`: namespace (privileged pods allowed), Role, admission policy with a test over all fields of `PodSpec`; the release's file `2k8s-edge-host-step.yaml`

## 2. 2k8s-hub

- [x] 2.1 The Job code of conversions in a package of its own, without a change for them
- [x] 2.2 The step's phase, before the versions, or after them on a node that is not Ready
- [x] 2.2a `withoutDrain` for nodes that keep their versions
- [x] 2.3 When a node is done; the revision label; a template of another revision
- [x] 2.4 `Invalid` without template or rights; what a node waits for

## 3. Tests and docs

- [x] 3.1 Unit tests of each scenario; RBAC test with the new manifest
- [ ] 3.2 Cluster test: a step alone, the same again, one that fails, Jobs that the hub may not make. Written; CI has not run it
- [x] 3.3 `docs/releases.md`: the contract, an example, what the step must keep to
