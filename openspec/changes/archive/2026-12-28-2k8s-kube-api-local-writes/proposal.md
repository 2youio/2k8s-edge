# Proposal

Stage S16 of `openspec/reference/2k8s-edge/README.md` (R7; decisions D2, D5, D7 and D12).
Needs S7. All Calico cases are listed in `openspec/reference/calico/README.md`.

## Why

With Calico's own IPAM (`calico-ipam`) a pod's address is written to the API before the pod starts. During an outage that write gets
`503`, so no pod gets a new sandbox, and after a reboot none on the pod network starts. Today such nodes need `host-local` on the
node's podCIDR instead, without the addresses of Calico's pools.

To answer the write with `200` and forget it is no way: the next pod would get the same address. It must be kept, shown when it is read
again, and delivered.

## What Changes

- **A preset can name resources whose writes the node keeps while it is offline and delivers later**, with a rule for which
  objects are the node's own. `2k8s-kube-api` knows nothing of Calico: it takes the objects as they are. The preset has all that is
  Calico's, so another component needs a preset and no new version:

  ```yaml
  enabled: [calico, calico-ipam]
  presets:
    # calico: its annotations, as today
    calico-ipam:
      localWrites:
        - resource: ipamblocks.crd.projectcalico.org
          verbs: [update]
          owned: {field: spec.affinity, value: "host:{node}"}
        - resource: ipamhandles.crd.projectcalico.org
          verbs: [create, update, delete]
          owned: {createdHere: true}
      refreshLists: [blockaffinities.crd.projectcalico.org]
  ```

- **Online writes go as they are**, to the apiserver, and its answer goes to the client. The node only keeps the newest version it has seen.
- **Offline**, a write of an owned object is recorded on disk before it is answered, with the apiserver's check of the
  `resourceVersion`. Reads on the node show it. All other writes get `503`, as today.
- **After the reconnect** the records are delivered with the credentials of the client that wrote them; until then the objects stay local.
  Where both sides changed an object that is still the node's, the node's content counts. An object that is no longer the node's is not
  overwritten: it is reported.
- **`refreshLists`** names resources that stay the core's alone: after a client's online write its stored lists of them are read again, so that an outage right after finds them up to date.
- **The sample config gets the preset `calico-ipam`**, not enabled.

## Capabilities

### New Capabilities

- `2k8s-edge/local-writes`: which writes are kept and delivered, how, and what is reported; `refreshLists`, for lists of what stays the core's; Calico's IPAM as the use case, with its setup.

### Modified Capabilities

- `2k8s-edge/offline-writes`: a preset has annotations, `localWrites`, `refreshLists`, or several of them.
- `2k8s-edge/disconnected-operation`: "Writes are refused, not queued" gets this exception.

## Impact

- `internal/kubeapi/offlinewrites` (config), `internal/kubeapi/cache` (record, overlay, delivery), a second file beside `cache.db`,
  a Node condition and metrics. Nothing in `2k8s-hub`, and no new rights.
- An older `2k8s-kube-api` refuses a config with `localWrites` or `refreshLists`, keeps the one it has, and `EdgeSoftwareCurrent` says so: upgrade the nodes first.
- Nothing changes on nodes whose presets have neither `localWrites` nor `refreshLists`.
