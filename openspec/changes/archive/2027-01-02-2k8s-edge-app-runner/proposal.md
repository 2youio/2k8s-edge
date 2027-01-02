# Proposal

Stage S20 of `openspec/reference/2k8s-edge/README.md` (R7, R14; decisions D7 and D17, and T1 to T6 of [the app tests](../../../reference/app-tests/README.md)). Needs S7 and S13.

## Why

Whether an app works on an edge node is known only for the few that the cluster tests have. Above all, nobody knows which apps come back when a host restarts during an outage.
Each app tried by hand costs the same work again: placing its pods, cutting the link, telling a fault of the edge from one of the app.

## What Changes

- **`tests/apps`**, a runner that takes an app from one file: installs it on edge nodes, runs its own suite or our short test, takes it through an outage, and puts the cluster back.
- **Two apps to prove it:** podinfo, which is small and has tests in its chart, and cert-manager, with webhooks, leases and a large suite.
- **A workflow `apps`**, weekly and by hand, a job per app.
- **`docs/apps.md`**: a table of apps, versions and results.
- What `tests/conformance` does to place pods and put the cluster back moves to a package that both use.

## Capabilities

### New Capabilities

- `2k8s-edge/app-compatibility`: which apps are tried on edge nodes, how, and what counts as passed.

## Impact

- `tests/apps`, `tests/conformance` (code moved, same behaviour), a flag of `tests/cluster/run.sh`, a workflow, docs. Nothing that is released.
