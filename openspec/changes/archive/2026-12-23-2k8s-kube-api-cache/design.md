# Design

Cross-stage decisions are in `openspec/reference/2k8s-edge/README.md`.

## C1 — Identity, not token, is the cache key

Pod tokens rotate, by default about every hour; a key per token would empty the cache at each rotation
and leave nothing for a token first seen offline. The identity is the token's `sub`
(`system:serviceaccount:<ns>:<name>`) once the apiserver has accepted that token once; offline
validation of a never-seen token is S7's (JWKS). The kubelet's identity is its certificate's
subject.

## C2 — One store, encodings at the edge of it

Storing each answer per `Accept` would double the cache and let the JSON and protobuf views of one
object disagree. Objects are stored once, in protobuf for built-in types (smaller, and what
client-go asks for first) and in JSON for custom resources (the apiserver has no protobuf for
them). Answers are encoded per request. Site-local (S6) and token (S7) filters work on decoded
objects, so they need this anyway.

## C3 — Resume from a resourceVersion, else replace by a list

A cache fed by a stream of deletes keeps an object for ever if it loses one. Here no event is lost silently: a
watch resumed from the last resourceVersion either gets every event since, or `410 Gone`, after which the selection is
listed, the store for it is replaced in one bbolt transaction, and local watchers get the
differences as events. Always re-listing would be simpler, but at 10 000 edges a hub restart
would mean thousands of lists of all Services and EndpointSlices at once (D8); resuming makes a
short outage cost only the missed events. How long the apiserver's watch window is decides how short
"short" is [?: S10 measures it].

## C4 — What is not cached

Answers that depend on more than the object (Tables, proxies, subresources other than `status`)
are passed through. A selection the cache has not seen online cannot be answered offline: the
first request after install must be online, which the join guarantees.

## C5 — Encodings of a watch

A watch stream is JSON lines or protobuf frames (`application/vnd.kubernetes.protobuf;stream=watch`).
Both are produced from the same decoded events; bookmarks in both.

## C6 — Differences from the apiserver

`tests/apidiff` sends the same 142 requests to the apiserver and to `2k8s-kube-api`, online and in an outage, and
fails at a difference that it does not list with a reason:

| When | Request | Answer, and why |
|---|---|---|
| always | without credentials | `401`, also where the cluster has rights for `system:anonymous` |
| always | a list with `limit` | the whole set, without `continue` |
| always | a watch from an old version | ends with 410 sooner than the apiserver's: the cache's history begins with its own first list |
| offline | writes, access reviews and token reviews | `503`: refused, and never sent later |
| offline | a read that was refused online | `503`: a refusal is not stored, as rights may have changed |
| offline | `HEAD` and `OPTIONS`, Tables, YAML and other types that the cache does not write, subresources but `status`, a watch by the path of an object or below `/watch/`, `resourceVersionMatch=Exact`, `continue`, field selectors but those of the proposal | `503`: not answered by the cache |
| offline | `status` of a custom resource that was not read by that path online | `503`: whether there is such a path, the object does not say |
| offline | invalid requests, types and groups that do not exist, paths of no resource but discovery, `/version` and OpenAPI | `503`: the apiserver alone knows them |
| offline | a version of the future | the newest that the cache has |
| offline | a token of the cluster that is not valid | `401` with a reason of the node's own |
| offline | any other token | `503`: the apiserver alone can judge it |

Two more are by design, and not in that list. A node with site-local endpoints gets EndpointSlices and Endpoints as its site
sees them, and never as Tables, whose cells cannot be filtered: `kubectl` then prints the objects itself. Pod statuses that
the kubelet has not delivered yet are shown to the node's own clients.

## C7 — Memory and disk

`TestBudget` runs the real process with the clients of a usual node: the kubelet, kube-proxy, CoreDNS, a CNI, and agents for
logs and metrics, with 60 pods on the node, 10 endpoints in each Service, and one node for 10 Services. All of them list at
once, as after a restart of the host. Measured on amd64 with the unit's `GOMEMLIMIT`, memory of the process's own:

| Services | all clients, at most | after a change of each Service | started offline, at most | `cache.db` |
|---|---|---|---|---|
| 1 000 | 69 MiB | 53 MiB | 68 MiB | 16 MiB |
| 10 000 | 394 MiB | 99 MiB | 390 MiB | 150 MiB |
| 20 000 | 608 MiB | 102 MiB | 638 MiB | 284 MiB |

- The unit has `GOMEMLIMIT=400MiB`, from which on Go frees memory sooner, and `MemoryMax=768M`, above the peak with 20 000
  Services: a process that is killed again and again would count as a bad release, and be rolled back. Pages of `cache.db` come on
  top, and the kernel takes them back first. Larger clusters need a drop-in.
- There is no limit of the disk: systemd has none for a directory, and `LimitFSIZE` would end the process at a write. The size follows
  what the clients read, about 15 KiB for a Service with its endpoints; bbolt uses freed pages again, and does not shrink the file.
