# Proposal

Stage S19 of `openspec/reference/2k8s-edge/README.md` (R3, R8, R9; decisions D7 and D17, and T4 to T6 of [the app tests](../../../reference/app-tests/README.md)). Needs S13.

## Why

Conformance is the smaller part of Kubernetes' e2e tests. The rest covers what apps use every day and conformance leaves out, such as volumes that are expanded, StatefulSets with volumes, and more of Services
and probes. The image that `tests/conformance` starts has these tests already, so a look at them costs little.

## What Changes

- **Four profiles** of `tests/conformance`: `apps`, `network`, `node` and `storage`, each the tests of that SIG that are not conformance tests and can run on two edge nodes.
- **Left out by rule:** tests that need a cloud, ssh, a feature gate that is off, or more nodes. What else is left out is listed with its reason, as exceptions are.
- The workflow `conformance` can run them by hand. Releases do not wait for them.
- `docs/conformance.md` gets their results in a part of its own: they are not part of the conformance claim.

## Capabilities

### Modified Capabilities

- `2k8s-edge/kubernetes-conformance`: profiles beyond conformance.

## Impact

- `tests/conformance` (profiles, exceptions, report), `.github/workflows/conformance.yaml`, docs. Nothing that is released.
