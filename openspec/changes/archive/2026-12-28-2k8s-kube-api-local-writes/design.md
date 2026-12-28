# Design

Marks: [v] checked, with how; [i] inferred; [?] to check. "Source" is that of Calico v3.33.1. "Kind" is that version with `calico-ipam`
and `blockSize: 25` in a kind cluster of Kubernetes 1.37: the audit log of its requests, and its behaviour behind a proxy that gave it other versions and UIDs.

## What Calico's IPAM writes

| Object | Whose | Written by a node when |
|---|---|---|
| `BlockAffinity` | one node's | it claims or gives up a block |
| `IPAMBlock` | the node in `spec.affinity`, `host:<node>` | each address taken or freed: an update with the `resourceVersion` read before, tried again after a `409` |
| `IPAMHandle` | the sandbox's, by its name `<network>.<container ID>`; no field names the node | a create, after a get that must say `404`; then an update that marks it deleted, and a delete with its UID |

[v: source, `lib/ipam/ipam.go`, `backend/k8s/resources/ipam_block.go`, `ipam_handle.go`; kind.] A pod start is a create of the handle, then an update
of the block; a pod stop an update of the block, then of the handle, and its deletion [v: kind]. calico-node with VXLAN does the same as a pod start when it first needs
its tunnel address, with a handle named after the node; when it starts again with one, it only reads [v: kind]. So all that a pod start writes concerns this
node only, once it has a block, provided that no other node may take addresses from the block (`strictAffinity`).

## L1 — Generic: a resource, verbs, and who owns the object

Two rules are enough for Calico, and neither names it:

- **`field` and `value`**: the object is the node's while that field has that value; `{node}` stands for the node's name. It is checked on
  the version stored before and on the one written, so a write can neither take nor give away an object.
- **`createdHere`**: the object is the node's if it was created through its `2k8s-kube-api`, online or offline, while the preset was
  enabled. It is for objects with names that no other node uses; so a get of a name that is not known offline gets `404`, not `503`. An
  object from before the preset was enabled is unknown in the same way, unless the client has read it before. For Calico that costs an address until its garbage collection [i].

Rejected: CEL, as in admission policies: it could say more, but nothing needs more yet, and a wrong rule is harder to see. An allocator in
`2k8s-kube-api` that knows blocks: it would follow Calico's format from version to version.

## L2 — The base must be the newest version

An address chosen from an old block may be in use. So for these resources the node keeps, apart from the per-identity cache, the newest
version seen in any answer to any client: a get, a list, a watch, or **a write, whose answer is stored before the client gets it**. The per-identity
cache does not take over the answer to an update. Without a base, writes get `503`. An answer that may be old, as to a list with
`resourceVersion=0`, can make a base newer, but not be one.

If the connection breaks between the apiserver's write and its answer, the client hears an error and does not use the address. The core has
it as taken and the node as free, which is harmless: the node's version is delivered later. If its answer comes after all, when the object has been
local since, whether or not it was written offline, the client gets `409` instead: the node's version does not have that address. A random test against a real
apiserver found this [v].

What the core can change meanwhile is Calico's garbage collection: it only frees addresses [v: source, `node/ipam.go` of kube-controllers]. It may
free that of a pod that still runs on the node, **also in a block that nobody wrote offline**. So after each outage the node compares every object it has
with the core's, not only those written, and until then the object stays local. It does so at a start too: it cannot know what happened while it was off.

A version of `2k8s-kube-api` without `localWrites` that ran in between, as after the rollback of a failed upgrade, may have let writes pass unseen. The bases would be old, and
an address in use would be given again. So each transaction of `cache.db` puts its own ID in the file. If at an opening the last one's is not there, another version has written since, and an older
one always does when it opens the file. The file then gets a new random **epoch**, in the same transaction as the next ID, so a crash cannot hide it. `local-writes.db` names the epoch that it goes with: with another, the bases are
dropped, and what was not delivered is set aside [v: tests, with each kind of stop]. A new `cache.db` in place of a damaged one, moved aside at an opening or in use,
names the epoch of that file as its previous one, if that file tells it, and the node goes on. If not, or if the file is gone and no damaged one is beside it, nobody knows which version ran, and it counts as another epoch: offline no pod gets
an address until the node has read the objects online. After that, addresses given in the outage are free on the core, until the pods are restarted as the condition says; an older version that ran leaves no better way.

**Lists of what the node does not keep.** The CNI plugin finds the node's blocks by a list of the `BlockAffinity` objects at each start of a pod. The cache had the one from before the claim, so after the
first pod of a pool the node did not know its new block offline [v: kind]. The objects cannot be in `localWrites`: the node's version would count after an outage, and which node has a block is the
core's to say. So a preset names them in `refreshLists`: after a client's own write its stored lists are read again, before it gets the answer.
- Calico repeats the same list: by labels, without a `resourceVersion`, and in pages, which the cache reads as one [v: source, `customresource.go`, `block_affinity.go`].
- A claim is a create (`pending`) and an update (`confirmed`), and each is followed by a refresh. After an outage in between, Calico has to confirm it first, gets `503`, and the pod waits [i: source, `getBlockFromAffinity`, `getPendingAffinity`].
- A get of the object is answered from the newest of what is stored, which is the list then. A watch that is ahead of the list wins, as with any list [v: tests].
- The answer to the write is read whole before the refresh, so an outage during it does not cost the client that answer [v: tests].

## L3 — Offline: record, then answer

- The same checks as the apiserver's: `409` for another `resourceVersion` or an existing name, `404` for a missing object, `409` for another UID.
- Only for an identity whose last write of that resource the apiserver has accepted; others get `503`, also after a `403` of an admission webhook. The node cannot evaluate RBAC.
- The record is synced to disk before the answer. The file is not `cache.db`, which is dropped when damaged and can be fetched again; this cannot. If `cache.db` is lost altogether, L2 applies.
- **Local versions**: `resourceVersion`s from 2^63 up, which etcd's signed revisions never reach. So a client that read a local version and
  writes after the switch back is recognised and gets `409`, which makes it read again. New objects get a random UID. Calico goes on with both, for blocks
  and handles, also when it deletes a handle by its UID [v: kind].
- Shown in gets and lists, to identities that the cache would show the object to, and to the one that created it. Not in watches: a
  watch goes on from the core's versions.

## L4 — After the reconnect

1. An object stays local, reads and writes, until it is delivered; the others go to the apiserver. No lock over a whole preset is needed: Calico writes handle
   and block apart from each other online too, and each has its own `resourceVersion`. A write during the delivery is noticed, and delivered next.
2. Each object is delivered as one write of its last state, not as a replay. Created and deleted offline: nothing is sent.
3. If the core's object is still at the base's version, it is updated. If it has moved but is the same object (UID) and still owned, the
   node's content replaces the core's all the same: **only this node takes addresses, so only it knows which are in use**. Calico goes on with such a
   block: later pods get free addresses, and the end of a pod frees its own [v: kind].
4. If it is gone, is another object, or is no longer owned, nothing is overwritten. The record is set aside and reported, and the resource goes
   on with the core's version. The same if the apiserver refuses the content. A `403` is not of the content: the node waits, and reports it after 5 minutes.
   So it does if the writer sends no request with a valid token.
5. Delivery repeats safely: a create that finds the same content, and a delete that finds nothing, are done. That a create is about to be sent is on disk
   before, so that its object is known as the node's own if the answer is lost.
6. What was set aside is named in the Node's condition `EdgeLocalWritesDelivered`, with a number and the preset's `ifLost`: what to do on the node. An administrator
   clears it by the Node's annotation `edge.2you.io/local-writes-cleared: "<number>"`. The object itself is in the log, once.

For Calico, 4 means that the node's block was given away during the outage while the Node stayed. Pods with addresses of that block must
be restarted, as another node may use them. If the Node was deleted, the block is free for others too, but then the node delivers nothing at all: the hub refuses
its certificate until it has been reset and has joined again, which removes its pods and its records. It is the risk that `host-local` has with a podCIDR.

kube-controllers also take an address for unused if its pod has none in its status and another sandbox in the annotation `containerID`, which the preset
`calico` does not deliver [v: source, `fromReplacedSandbox`]. The kubelet's status is there before `leakGracePeriod` is over, and they ask the apiserver once more.

A pod whose handle the garbage collection has deleted keeps its address in the block; when the pod ends, Calico finds no handle and leaves the address to the
next garbage collection [v: source].

## L5 — With the writer's credentials

Neither `2k8s-kube-api` nor `2k8s-hub` gets rights to these objects (D2, D5): the node delivers with the writer's own token, or, if it has none that is valid, with one of another
client on the node that writes the resource: so those that write one resource must be trusted alike. After a `403` no other is tried. Tokens are kept in
memory only, so after a restart, or if the token has expired, the node waits for the next request of one of them. calico-node makes some
every minute [v: source, `startup.go`, `MonitorIPAddressSubnets`]. The audit log shows whose token it was.

Therefore in Calico's setup the CNI plugin and calico-node use one ServiceAccount: both write to the block, calico-node for its tunnel address.

## L6 — What it costs in Calico's config

- `strictAffinity: true`: else another node may take an address from the block [v: source, `ipam.go`].
- **One block per node or several.** kube-controllers takes a block that is empty on the core from a node that has more than one, once it has been empty for
  `leakGracePeriod` [v: source, `node/ipam.go`, `releaseUnusedBlocks`], while the node, offline, may be filling it. So either:
  - `maxBlocksPerHost: 1`, which needs `strictAffinity` [v: source, `SetIPAMConfig`]: such a block is never taken; or
  - more, or unset (then up to 20 [v: source, `ipam.go`]), with `leakGracePeriod: 720h` recommended, in place of 15 minutes. It must be longer than the longest outage. It
    counts from when the block became empty, not from the start of the outage, or from the last start of kube-controllers, whichever is later [v: source, `ipam_allocation.go`]: so a block
    that was empty for long before an outage may be taken early in it. After that, L4.4 applies: nothing is overwritten, and the conflict is reported. The same period
    is how long a leaked address stays taken, in the whole cluster. `0` turns the garbage collection of addresses off: not recommended.
- Pools for certain pods or namespaces give a node several blocks also with `maxBlocksPerHost: 1`, which counts only the blocks in the pools allowed for the pod
  [v: source, `ipam.go`]. So they need the longer period too, and offline such a pod starts only if the node already has a block in its pool.
- These settings hold for the whole cluster, core nodes included. The blocks of a node limit its pods: a /26 has 64 addresses, the kubelet's default is 110 pods, and none is claimed
  offline. `blockSize: 25`, with 128, is recommended. It cannot be changed in a pool that exists [i].

## Alternatives

| | Why not |
|---|---|
| `host-local` on the podCIDR | it works too, and needs no writes, but gives no addresses of Calico's pools, no reservations and no `calicoctl ipam`: `openspec/reference/calico/README.md` compares both |
| Answer `200` and forget | two pods with one address |
| A local etcd or apiserver per node | a second control plane to run and to merge |
| Queue and replay all writes | the core has moved on; for most objects somebody else writes too, and nobody can say who is right |

## Limits

- No block is claimed offline: a node needs one from before the outage, and when all it has are full, new pods wait.
- If the refresh of `refreshLists` fails right after a claim, as when the outage begins just then, or if the client leaves before the apiserver's answer has come, the node does not know that block offline: new pods wait [v: tests].
- A lost record file loses which addresses are taken. If a file beside it says that something was not delivered, the node refuses offline writes and says so
  until an administrator clears it; its pods must be restarted. If all was delivered, it starts afresh with what it reads online.
- An object that nobody on the node has written since the preset was enabled has no writer to deliver it: after an outage the core's version counts.
- Not kept: server-side apply, `dryRun`, `generateName`, `deletecollection`, foreground deletion, and objects with finalizers. They get `503`.
- While an object waits for its delivery with the tunnel up, some reads show the core's version: Tables, as `kubectl get` asks for, and lists with
  `continue`, `resourceVersionMatch=Exact` or selectors that the cache does not know, and all with impersonation or an expired token. Writes with impersonation get `503` until then.
- KubeVirt virtual machines that keep their address over a migration use handles that several nodes share: not `createdHere`.
- The apiserver reaches pods through the hub only by podCIDR (`pod-ranges`), so not those with addresses of a pool.
- Defaults and pruning of the CRD's schema, and webhooks, apply only at delivery.
