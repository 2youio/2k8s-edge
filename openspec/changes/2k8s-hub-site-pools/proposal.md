# Proposal

Stage S19 of `openspec/reference/2k8s-edge/README.md` (R7, R8, R13; decisions D6, D10, D12). Needs S8, S17 and S18.

## Why

With Calico's IPAM a site needs an `IPPool` of its own, made by hand before its first node, with a range that overlaps nothing. Nothing checks that. If the pool is
missing or wrong, the node still gets `Ready`, and its pods stay in `ContainerCreating`. The `Site` does not help: `2k8s-hub` makes one from any label value, so a
typo in the label makes a new site, and with `--pod-cidrs=none` its range is not used at all.

So the order is turned around. A person makes the `Site` first, the hub makes what the site needs, and only then do nodes join.

## What Changes

- **The hub makes the site's Calico `IPPool`** from the `Site`, keeps it as it should be, and takes over one made by hand that is the same. This is off until it is turned on.
- **The range is given or chosen.** `podCIDR` in the `Site` is used as it is. Without it the hub takes a free range, inside one that the cluster's owner has set aside for sites.
- **Sizes are per site, with defaults for the cluster:** the length of a chosen range (new field `podCIDRMaskSize`, /20), and the block of a node (`nodeCIDRMaskSize`, /26), which
  becomes the pool's `blockSize`.
- **Settings for all sites** are in the ConfigMap `2k8s-edge/site-settings`, read without a restart of the hubs.
- **The `Site` says whether nodes can join:** the condition `Ready`, and in the status the range, the block size and the pool's name.
- **A new node waits for its `Site`** with the taint that it has already, until the `Site` is there and `Ready`. An event on the node says what is missing.
- **BREAKING: the hub no longer makes a `Site` from a label.** Those that it has made stay.
- **The hub sets the zone of a node from its site,** so that a node needs one label and not two.
- **A `Site` is deleted in order:** it stays until no node is in it and no block of its pool is in use.

## Not in this change

- Several ranges for one site. A list can be added beside `podCIDR` later.
- A range that the hub chooses for `host-local`. There the range of a `Site` is used as today.
- Moving a running node to another site: its pods keep their addresses until they are made again.
- A `Site` for KubeEdge alone. In a cluster with nodes of both kinds the hub keeps NodeGroups in step as today.
- A count of the free blocks of a pool.

## Capabilities

### New Capabilities

- `2k8s-edge/site-pools`: the `IPPool` of a `Site`, how its range is found, and when it goes.

### Modified Capabilities

- `2k8s-edge/node-lifecycle`: `Site`s are made by people, have the condition `Ready`, and new nodes wait for theirs.
- `2k8s-edge/site-local-endpoints`: the hub sets the zone from the site.
- `2k8s-edge/kubeedge-upgrade`: a NodeGroup makes no `Site`; make it before its nodes are converted.

## Impact

- `api/edge/v1alpha1`, `internal/controller/site`, `internal/controller/podcidr`, `internal/controller/leader`, `cmd/2k8s-hub`, the docs and `tests/cluster`. Nothing changes in
  `2k8s-kube-api`, `join.sh` and `node.sh`.
- **New rights of the hub:** `patch` on `Site`s, for the finalizer; read `site-settings`. To make pools it also needs to write `IPPool`s and list `IPAMBlock`s. These rights are in a
  manifest of their own, for clusters with Calico only, and an admission policy limits them to the pools of `Site`s.
- **Who must act at the upgrade:** whoever relied on the hub to make `Site`s. Nodes that are in the cluster go on; new ones wait until their `Site` is there.
- **Removal of 2k8s-edge:** delete the `Site`s while the hubs still run, or their finalizers keep the CRD.
