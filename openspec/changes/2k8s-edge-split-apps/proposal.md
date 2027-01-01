# Proposal

Stage S25 of `openspec/reference/2k8s-edge/README.md` (R3, R14; decision D17, and T2 of [the app tests](../../reference/app-tests/README.md)). Needs S22.

## Why

Many will run an operator once, on the core, for apps on many edges. That is not what the other stages test. Ordinary pods of the core do not reach pods on edge nodes (D17), so an operator that
calls its pods, as for their status, a backup or a switch of the primary, fails there, often without saying why. Users need to know before they install.

## What Changes

- **The layout `split`** of `tests/apps`: what the app's file calls a controller runs on the core, the rest on the edge nodes.
- For each operator of the corpus that has one: what works, what does not, and which connection is missing.
- **A table in `docs/apps.md`** with three answers: works, works in part, or needs pods of the core to reach those of the edge.
- The same again with a CNI that joins core and edge, for those with the last answer.

No change of what the hub carries. If the table shows that many operators need it, whether D17 should be widened is a question for the reference.

## Capabilities

### Modified Capabilities

- `2k8s-edge/app-compatibility`: operators on the core.

## Impact

- `tests/apps`, docs.
