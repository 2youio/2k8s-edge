# Proposal

Stage S21 of `openspec/reference/2k8s-edge/README.md` (R4, R5, R6, R7; decisions D5 and D7, and T3 to T6 of [the app tests](../../../reference/app-tests/README.md)). Needs S20.

## Why

`2k8s-kube-api` answers every client on an edge node, and our tests use client-go and `kubectl`. Programs in Python, Java and Rust ask in other ways: JSON only, lists in pages, watches that are resumed
differently, other handling of `410` and `503`. What goes wrong there looks to its user like a fault of the app.

## What Changes

- The tests of the clients for Python, Java (both), Rust and Go run in pods on an edge node, against the node's API. They are entries of `tests/apps`.
- **A small program per client** for what their tests lack, the outage: an informer that runs through it, a start while offline, and leader election that is lost and won again.

## Capabilities

### Modified Capabilities

- `2k8s-edge/app-compatibility`: API clients.

## Impact

- `tests/apps/corpus/client-*`, images that CI builds and does not publish, `docs/apps.md`.
