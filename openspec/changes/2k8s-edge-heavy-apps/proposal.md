# Proposal

Stage S24 of `openspec/reference/2k8s-edge/README.md` (R7, R9, R14; decisions D7 and D17, and T2, T5 and T6 of [the app tests](../../reference/app-tests/README.md)). Needs S22.

## Why

Storage systems, virtual machines, service meshes and CNIs work closest to the node, and so have the most to get wrong on an edge. They need block devices, kernel modules, nested virtualisation or more memory
than GitHub's runners and edge nodes in Docker have.

## What Changes

- **A cluster of virtual machines:** `tests/cluster/run.sh --machines vm` makes the edge nodes as virtual machines on one Linux host with KVM, with a second disk each. All else is as with Docker, the cut link too.
- Entries for what the [corpus](../../reference/app-tests/README.md#the-corpus) gives to S24: network, storage and backup, KubeVirt and node agents, large databases, serverless, GitLab, and load on two nodes.
- They are started by hand, before a release that changes something near them. CI does not run them.

## Capabilities

### Modified Capabilities

- `2k8s-edge/app-compatibility`: apps that need real machines.

## Impact

- `tests/cluster`, `tests/apps/corpus/`, docs. A machine with KVM and some 64 GB of memory [?], which someone has to provide.
