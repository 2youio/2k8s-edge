# Design

Cross-stage decisions are D1–D7 in `openspec/reference/2k8s-edge/README.md`.

## C1 — Identity, not token, is the cache key

Pod tokens rotate every 24 hours at most; a key per token would empty the cache at each rotation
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

The `meta_v2` ghosts came from applying a stream of deletes to a persistent store and losing one
(`ke/meta-v2-ghost-check/README.md`). Here no event is lost silently: a watch resumed from the
last resourceVersion either gets every event since, or `410 Gone`, after which the selection is
listed, the store for it is replaced in one bbolt transaction, and local watchers get the
differences as events. Always re-listing would be simpler, but at 10 000 edges a hub restart
would mean thousands of lists of all Services and EndpointSlices at once (D8); resuming makes a
short outage cost only the missed events. How long the apiserver's watch window is on
k8s-dqlite decides how short "short" is [?: measured in task 6.2].

## C4 — What is not cached

Answers that depend on more than the object (Tables, proxies, subresources other than `status`)
are passed through. A selection the cache has not seen online cannot be answered offline: the
first request after install must be online, which the join guarantees.

## C5 — Encodings of a watch

A watch stream is JSON lines or protobuf frames (`application/vnd.kubernetes.protobuf;stream=watch`).
Both are produced from the same decoded events; bookmarks in both.
