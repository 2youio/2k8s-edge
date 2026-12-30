# Design

Marks: [v] checked, with how; [i] inferred; [?] to check.

## Context

See `proposal.md` for the reasons. Today [v: code of 26.12.0-rc6]:

- `site.StatusReconciler` makes a `Site` for each label value in use, and is the only writer of its status, which it replaces as a whole.
- `podcidr.Allocator` gives podCIDRs, and takes the taint `edge.2you.io/pod-cidr-pending` off. A node whose `Site` is missing waits already, but only until the hub has made that `Site`.
- `podcidr.CalicoPools` takes each enabled pool as reserved. So a `Site` whose range is that of its own pool is in conflict with it.
- The controllers run on one hub at a time, under a Lease.

## Goals / Non-Goals

**Goals:** one object to make for a site; an error before a node joins and not after it; no change where Calico is not used or `site-settings` is not set.

**Non-Goals:** anything about Calico beside the pools of sites. `strictAffinity`, `leakGracePeriod` and the DaemonSet stay the owner's.

## Decisions

### P1 — The settings for all sites are a ConfigMap, not flags

```yaml
apiVersion: v1
kind: ConfigMap
metadata: {name: site-settings, namespace: 2k8s-edge}
data:
  sites: |
    pools: calico              # make an IPPool for each Site; without it none is made
    podCIDR: 10.64.0.0/10      # the ranges of all sites are in it; needed to choose one
    reservedCIDRs: [10.64.0.0/20]
    podCIDRMaskSize: 20        # the length of a range that the hub chooses; default 20
    nodeCIDRMaskSize: 26       # the block of a node; default 26
    ipPool:                    # further fields of each IPPool
      vxlanMode: Always
      natOutgoing: true
```

What the hub needs for itself is a flag of its DaemonSet; what is set for nodes is a ConfigMap in `2k8s-edge` that is read while it runs, as `kubelet-config` and `node-settings` [v]. The
settings of sites are of the second kind:

- **No restart.** A flag changes the DaemonSet, and each hub closes its tunnels when it stops. That is a high price for another default size.
- **Others can read it:** an installer that checks a range before it makes a `Site`, or an admission policy, which can take a ConfigMap as its parameter and not a flag.

The hub reads it strictly: an unknown field is an error in the status, and not ignored. It reads it again when it looks at a `Site`, at most every 10 seconds, and looks at each `Site` every
30 seconds. So it needs no watch, and no right to list ConfigMaps.

The sizes, the range and the reserved ranges are for sites to come. `ipPool` is for all: how the packets of a site travel is a matter of the network and not of the day on which the site was
made. Only `vxlanMode`, `ipipMode`, `natOutgoing` and `disableBGPExport` can be set there; the other fields are the hub's, or would take the pool from its site.
 The ConfigMap is not in the release's manifest, so that an upgrade does not overwrite it.

*Rejected:* flags, for the reasons above. A CRD for the settings: one object with five fields, with no status of its own. Fixed ranges in the code: which are free is different in each
cluster.

### P2 — One field for the block of a node

`nodeCIDRMaskSize` means "how many addresses a node gets at a time" with both IPAMs: the length of its podCIDR with `host-local`, and `blockSize` of the pool with Calico. The default is 26 in
both [v: `DefaultNodeCIDRMaskSize`; Calico's default]. A second field for Calico alone could contradict it.

What the sizes mean for a site, to be said in the docs:

| `nodeCIDRMaskSize` | Addresses in a block | Blocks in a /20 |
|---|---|---|
| 26 | 64 | 64 |
| 25 | 128 | 32 |

Offline a node cannot claim another block [v: `reference/calico`]. So with 26 a node that is offline has 64 addresses, its tunnel address included, for as many pods of the pod network; with the
kubelet's default of 110 pods, 25 is the safe choice. Neither can be changed once the pool is there, so the owner chooses the default for the cluster before the first site.

`podCIDRMaskSize` is new, and is used only when the hub chooses the range. Without pools both stay as before once `podCIDR` is set, as nodes may have podCIDRs of it. While a `Site` waits for its pool nothing has been given out, so both can be put right then.

Calico takes 20 to 32 for `blockSize` [v: its docs], the CRD 8 to 30. The hub checks that, not the CRD: with
`host-local` the other values are right.

### P3 — The hub chooses only inside a range that it was given

S17 has left out a range that the hub chooses, because it cannot see the networks at the sites. That still holds. So the owner names one range that is free at all sites, and what is taken in
it (`reservedCIDRs`); the hub chooses there and nowhere else. If it is not set, each `Site` needs its own `podCIDR`.

A given `podCIDR` must be in it too, if it is set: kube-proxy's `clusterCIDR` and firewalls are often written for that one range.

*The search:* the lowest free range. Taken are all `IPPool`s, disabled ones too; the ranges of other `Site`s, in spec and status; `--default-pod-cidr`; `reservedCIDRs`; podCIDRs and
`InternalIP`s of nodes. Ranges with `IPAMBlock`s that a deleted pool has left are taken last. The hub reads all this from the apiserver and not from its cache.

*The record:* the choice goes to `status.podCIDR` and `status.nodeCIDRMaskSize` before the pool is made. If the hub ends in between, the next leader goes on with it. Once the pool is there, the pool with
the `Site`'s label is the record: an older hub that leads during an upgrade replaces the whole status and drops these fields [v: `site.StatusReconciler`]. The choice is not written into the
spec, which stays the operator's. The rule that it cannot be changed compares the new spec with the old status. That works: the apiserver copies the old status into the new object before it
validates it [v: `PrepareForUpdate` in `customresource/strategy.go`, 0.31; `TestRangeStays` with an apiserver 1.37].

### P4 — The site's range is either for the pool or for podCIDRs

`NoFreeBlock` is the one reason that does not hold a node back by itself: the hub counts free blocks at intervals, so it looks for one when the node is there.

With `pools: calico` podCIDRs come from `--default-pod-cidr` only, or there are none. Else `host-local` and Calico could give out one address twice.

A `Site` keeps its pool when `pools` is taken out of the settings (`status.ipPool`). So its range stays the pool's then, too: no podCIDRs come from it, and it is in no conflict with the pool.

For the hub's own check the pool of a `Site` does not count against that `Site`. All others count as today. When pools are turned on in a cluster that has given podCIDRs from a `Site`'s range, that
`Site` gets no pool, with the reason `Overlap` and the nodes' names, until these nodes are gone or joined again.

### P5 — The taint that is there already

A node with a site waits with `edge.2you.io/pod-cidr-pending`, which `join.sh` sets and which a conversion sets too [v: `node.sh`]. Its name fits: the node waits for its addresses. So neither
script changes, and older nodes can join a newer hub.

Only `2k8s-hub` takes it off, and nobody puts it back. A `Site` that is no longer `Ready` later does not touch the nodes in it.

*Rejected:* an admission policy that refuses a Node with an unknown site. The kubelet would repeat its registration, and the reason would be only in the log on the host.

A calico-node that tolerates the taint starts at once. Without a pool for the node it has no tunnel address then [i], and must get one when the pool is there without a restart [v: `calico-ipam.sh`, a node that waits for its `Site`].
One that does not tolerate it starts when the `Site` is `Ready`; until then the node is `NotReady` [v: on a cluster with such a DaemonSet].

### P6 — No `Site` from a label

The `Site` that the hub made was empty, so it held nothing that the label did not. It hid the typo, though, and a `Site` that was deleted came back while a node had its label. The counts per site are still there, once the
`Site` is made.

*Rejected:* to make it and mark it as not `Ready`. Someone would still have to find out which of the `Site`s are meant.

### P7 — The zone

The filter needs zone and site to be the same (D6), so two labels are one more way to be wrong. The hub writes the zone in the same patch that takes off the taint, so no pod has started before; for
later changes S18 corrects the endpoints. An annotation says that the zone is the hub's, so that it can take it off again with the site.

In a cluster with KubeEdge nodes the controller of NodeGroups sets the zone already [v]. It goes on for all edge nodes, and this one leaves them alone while it runs.

### P8 — Pools: names, take-over, rights

- **Name:** that of the `Site`, and the label `edge.2you.io/site`. The label says whose it is, since a pool that is taken over keeps its name.
- **Take-over** goes by the range. Which fields count: all that the hub would set, and none that it would not. `nodeSelector` may have single or double quotes. A pool that differs is left alone,
  because a change of `vxlanMode` in a running pool can cut off its nodes.
- **Afterwards** a changed field is put back. `cidr` and `blockSize` cannot be changed in place, so a pool that was made again by hand with others is reported and not replaced.
- **API:** `crd.projectcalico.org/v1`, which the hub reads already. It does not go through Calico's defaults, so the hub writes `ipipMode`, `vxlanMode` and `allowedUses` always.
- **Rights:** in `2k8s-edge-calico.yaml`, as those for KubeEdge are in `2k8s-edge-kubeedge.yaml`. A cluster without Calico gives the hub none of them.

### P9 — The deletion

Calico gives new addresses from a disabled pool to nobody, and pods keep theirs. So the hub waits for the nodes, disables the pool, waits 10 seconds for a node that joins just then, looks at the
`IPAMBlock`s, and deletes the pool when no address in them is given out. A block alone does not count: a node keeps an empty one. A pool that is deleted while its addresses are in use would leave
pods without a route that leads out [i].

Calico frees the blocks of a deleted node by itself, but not while a pod of it is still listed, as one of a StatefulSet can be. Hence the 15 minutes, after which addresses of nodes that no longer
exist do not count.

The finalizer is set for each `Site`, also without pools: otherwise a `Site` could go while nodes are in it, and they would lose their settings.

## Risks / Trade-offs

- **A `Site` cannot be deleted without a hub.** → `docs/install.md`: delete the `Site`s first, then 2k8s-edge.
- **Someone relies on the `Site`s that the hub made.** → The nodes that are there are not touched, new ones say in an event what to do, and it is in the notes of the release.
- **More rights for the hub.** → A manifest of their own, and a policy that limits them to pools of `Site`s.
- **A site at which the chosen range is used by the local network.** The hub cannot see that. → `podCIDR` in the `Site`, and `reservedCIDRs`.
- **A `Site` that nobody needs gets a pool too**, such as one that an older hub made from a label. → Delete those first; see the migration.
- **An empty `IPAMBlock` of a node that still runs can outlive its pool**, until Calico collects it. A new site with that range and another block size can then have a block that overlaps it [i]. → Such ranges are chosen last; nobody should give one by hand right after a deletion.
- **The pool is full, and the `Site` is still `Ready`.** → Not in this change; `calicoctl ipam show` tells.

## Migration Plan

1. Before the upgrade, or right after it: make the `Site`s that are missing. `kubectl get nodes -L topology.2you.io/site` shows the labels, `kubectl get sites` what is there.
2. Upgrade the hubs and the CRD. Nothing changes for the nodes. Make `site-settings` only when all hubs are new: an older one drops the choice from the status.
3. For pools: delete the `Site`s that no node needs, as each gets a pool. Apply `2k8s-edge-calico.yaml`, then make `site-settings`. To take over the pools made by hand, first set `podCIDR` and `nodeCIDRMaskSize` of each `Site` to those of its pool.
4. **Back:** delete `site-settings`. The pools stay and work. An older hub makes `Site`s again and cannot remove the finalizer: take it off by hand from a `Site` that is to be deleted.
