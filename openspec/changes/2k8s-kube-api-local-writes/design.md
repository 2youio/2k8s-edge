# Design

Marks: [v] checked, with how; [i] inferred; [?] to check. "Source" is that of Calico v3.33.1. Nothing here has been run.

## What Calico's IPAM writes

| Object | Whose | Written by a node when |
|---|---|---|
| `BlockAffinity` | one node's | it claims or gives up a block |
| `IPAMBlock` | the node in `spec.affinity`, `host:<node>` | each address taken or freed: an update with the `resourceVersion` read before, tried again after a `409` |
| `IPAMHandle` | the sandbox's, by its name `<network>.<container ID>`; no field names the node | a create, after a get that must say `404`; then an update that marks it deleted, and a delete with its UID |

[v: source, `lib/ipam/ipam.go`, `backend/k8s/resources/ipam_block.go`, `ipam_handle.go`.] So all that a pod start writes concerns this
node only, once it has a block, provided that no other node may take addresses from the block (`strictAffinity`).

## L1 — Generic: a resource, verbs, and who owns the object

Two rules are enough for Calico, and neither names it:

- **`field` and `value`**: the object is the node's while that field has that value; `{node}` stands for the node's name. It is checked on
  the version stored before and on the one written, so a write can neither take nor give away an object.
- **`createdHere`**: the object is the node's if it was created through its `2k8s-kube-api`, online or offline, while the preset was
  enabled. It is for objects with names that no other node uses; so a get of a name that is not known offline gets `404`, not `503`. An
  object from before the preset was enabled is unknown in the same way. For Calico that costs an address until its garbage collection [i].

Rejected: CEL, as in admission policies: it could say more, but nothing needs more yet, and a wrong rule is harder to see. An allocator in
`2k8s-kube-api` that knows blocks: it would follow Calico's format from version to version.

## L2 — The base must be the newest version

An address chosen from an old block may be in use. So for these resources the node keeps, apart from the per-identity cache, the newest
version seen in any answer to any client: a get, a list, a watch, or **a write, whose answer is stored before the client gets it**. Today the
cache does not take over the answer to an update. Without a base, writes get `503`.

If the connection breaks between the apiserver's write and its answer, the client hears an error and does not use the address. The core has
it as taken and the node as free, which is harmless: the node's version is delivered later.

What the core can change meanwhile is Calico's garbage collection: it only frees addresses [v: source, `node/ipam.go` of kube-controllers].

## L3 — Offline: record, then answer

- The same checks as the apiserver's: `409` for another `resourceVersion` or an existing name, `404` for a missing object, `409` for another UID.
- Only for an identity whose write of that resource the apiserver has accepted before; others get `503`. The node cannot evaluate RBAC.
- The record is synced to disk before the answer. The file is not `cache.db`, which is dropped when damaged and can be fetched again; this cannot.
- **Local versions**: `resourceVersion`s from 2^63 up, which etcd's signed revisions never reach. So a client that read a local version and
  writes after the switch back is recognised and gets `409`, which makes it read again. New objects get a random UID.
- Shown in gets and lists, to identities that the cache would show the object to, and to the one that created it. Not in watches: a
  watch goes on from the core's versions.

## L4 — After the reconnect

1. While any record of a preset is not delivered, its resources stay local, reads and writes. The switch happens under a lock when none is left.
2. Each object is delivered as one write of its last state, not as a replay. Created and deleted offline: nothing is sent.
3. If the core's object is still at the base's version, it is updated. If it has moved but is the same object (UID) and still owned, the
   node's content replaces the core's all the same: **only this node takes addresses, so only it knows which are in use**.
4. If it is gone, is another object, or is no longer owned, nothing is overwritten. The record is set aside and reported, and the resource goes
   on with the core's version. The same if the apiserver refuses the content.
5. Delivery repeats safely: a create that finds the same content, and a delete that finds nothing, are done.

For Calico, 4 means that the node's block was given away: its Node was deleted during the outage. Pods with addresses of that block must
be restarted, as another node may use them. It is the risk that `host-local` has with a podCIDR.

## L5 — With the writer's credentials

Neither `2k8s-kube-api` nor `2k8s-hub` gets rights to these objects (D2, D5): the node delivers with the writer's own token. Tokens are kept in
memory only, so after a restart, or if the token has expired, the node waits for the next request of that identity. calico-node makes some
every minute [v: source, `startup.go`, `MonitorIPAddressSubnets`]. The audit log shows the writer.

Therefore in Calico's setup the CNI plugin and calico-node use one ServiceAccount: both write to the block, calico-node for its tunnel address.

## L6 — What it costs in Calico's config

- `strictAffinity: true`: else another node may take an address from the block [v: source, `ipam.go`].
- `maxBlocksPerHost: 1`: kube-controllers takes an empty block from a node that has more than one [v: source, `node/ipam.go`], while the node,
  offline, may be filling it. It needs `strictAffinity` [v: source, `SetIPAMConfig`].
- Both hold for the whole cluster, core nodes included. With one block per node its size limits the pods: a /26 has 64 addresses, the kubelet's default
  is 110 pods. `blockSize: 25`, with 128, is recommended. It cannot be changed in a pool that exists [i]. **Where core nodes use more than one block, this
  setup is not possible**, and `host-local` is the way.

## Alternatives

| | Why not |
|---|---|
| `host-local` on the podCIDR | nothing against it: built, needs no writes, and has the same limits as one block per node. Recommended unless the cluster needs Calico's pools, reservations or `calicoctl ipam` for edge nodes |
| Answer `200` and forget | two pods with one address |
| A local etcd or apiserver per node | a second control plane to run and to merge |
| Queue and replay all writes | the core has moved on; for most objects somebody else writes too, and nobody can say who is right |

## Limits

- No block is claimed offline: a node needs one from before the outage, and when it is full, new pods wait.
- A lost record file (a dead disk) loses which addresses are taken. The node then refuses offline writes and says so; its pods must be restarted.
- KubeVirt virtual machines that keep their address over a migration use handles that several nodes share: not `createdHere`.
- The apiserver reaches pods through the hub only by podCIDR (`pod-ranges`), so not those with addresses of a pool.
- Defaults and pruning of the CRD's schema, and webhooks, apply only at delivery.
