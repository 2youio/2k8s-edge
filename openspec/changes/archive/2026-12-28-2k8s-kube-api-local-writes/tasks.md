# Tasks

## 1. Before starting

- [x] 1.1 kind with `calico-ipam`, no outage: record every request of a pod's start and stop and of calico-node's start; compare with the table in the design.
  Seen: as in the table; calico-node without a tunnel address writes none of these objects
- [x] 1.2 The same with VXLAN on: which objects calico-node writes for its tunnel address, also at a start when it has one.
  Seen: the handle `vxlan-tunnel-addr-<node>` and the block once, nothing at later starts
- [x] 1.3 Check that Calico goes on with a block and handles whose `resourceVersion` and UID are local ones, and with a block that the node's content has replaced.
  Seen, through a proxy that maps both: pods and calico-node start and stop, and after a replacement addresses are given and freed as before
- [x] 1.4 Decide: worth building, or is `host-local` enough? To be built

## 2. Config

- [x] 2.1 `localWrites` in a preset: parse, check the resource, verbs and rule; refuse core resources, Secrets, and two presets with one resource.
  Seen: `TestLocalWrites` in `offlinewrites`, with each refusal
- [x] 2.2 The preset `calico-ipam` in `deploy/node/offline-writes.yaml`, not enabled; README: when a resource is safe there.
  Seen: `TestSample` parses the file as shipped

## 3. Record

- [x] 3.1 The newest version of each owned object, from every answer, writes included, stored before the client is answered.
  Seen: `TestLocalWritesOnline`, `TestLocalWritesSeen`, `TestLocalWritesOvertaken`
- [x] 3.2 Names created here; `404` for others offline.
  Seen: `TestLocalWritesOffline`, `TestLocalWritesUnknown` (no version known)
- [x] 3.3 Offline create, update, patch and delete with the apiserver's checks; synced before the answer.
  Seen: `TestLocalWritesOffline`, `TestLocalWritesRefused`
- [x] 3.4 Gets and lists show the records; versions from 2^63 up get `409` online.
  Seen: `TestLocalWritesLists`, `TestLocalVersionsAreRefused`
- [x] 3.5 `refreshLists`: a client's stored lists of a resource are read again after its own write, before it gets the answer.
  Seen: `TestRefreshLists`, `TestRefreshListsOnly`, `TestRefreshListsFails`, `TestRefreshListsBesideWatch`, `TestRefreshListsKept`, `TestRefreshListsAtOnce`, `TestRefreshListsClientLeaves`, `TestRefreshListsForbidden`

## 4. Delivery

- [x] 4.1 Deliver with the writer's credentials, wait for them after a restart; an object stays local until it is delivered.
  Seen: `TestLocalWritesLostAnswers`, `TestLocalWritesDuringDelivery`, `TestLocalWritesRecreated`
- [x] 4.2 Conflicts: set aside, the Node condition, metrics, how to clear them.
  Seen: `TestLocalWritesConflicts`, `TestLocalWritesWriterForbidden`
- [x] 4.3 A damaged or lost record file.
  Seen: `TestLocalWritesFileLost`; for `cache.db` lost, damaged, or used by an older version: `TestLocalWritesBypassed`
- [x] 4.4 Compare all objects after an outage and at a start, not only those written.
  Seen: `TestLocalWritesUnverified`, `TestLocalWritesGoneFromList`

## 5. Tests

- [x] 5.1 Unit tests for each scenario.
  Seen: they pass, with `-race`
- [x] 5.2 Random starts, stops, crashes and connection losses against a real apiserver: no address twice, and the core equals the node at the end
  Seen: `TestLocalWritesAtRandom` with `-race`, 4 runs of 100 s: 14,796 sandboxes started, 485 outages, 405 crashes
- [x] 5.3 `tests/cluster/run.sh --with calico-ipam`, two edge nodes: a reboot offline, new sandboxes, reconnect; a Node deleted during the outage
  Seen: it passes on kind 1.37 in 36 minutes, also with an outage right after a block was claimed. `--with calico` and the plain test pass too

## 6. Docs

- [x] 6.1 At archiving, see that "Use case" and "Setup" are in the main spec, under its purpose
- [x] 6.2 `docs/requirements.md`, `deploy/node/README.md`, the comparison in the README, `openspec/reference/calico/README.md`
