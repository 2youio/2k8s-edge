# Proposal

Stage S4 of `openspec/reference/2k8s-edge/README.md` (R4, R6; decision D5). Needs S2.

## Why

After S2, `2k8s-kube-api` passes every request through, so an edge node's kubelet and
DaemonSets stop seeing the API whenever the tunnel is down, and every watch crosses the WAN once
per client. MetaServer cached, but with ghost rows (KEDEV-535, KEDEV-770), empty-UID rows after
failed writes, JSON-only bodies until fork build 45, and writes made with cloudcore's rights.

## What Changes

- **`2k8s-kube-api` terminates the local connection** on `127.0.0.1:10550` with a serving
  certificate of a per-cluster edge CA (`2k8s-edge/2k8s-kube-api-ca`, its public part published
  to edge pods as today's MetaServer CA is), and authenticates each client: a bearer token, or
  the kubelet's client certificate.
- **Upstream with the client's own credentials** (D5): a bearer token as is; the kubelet's
  requests with the kubelet's current client certificate, read from
  `/var/lib/kubelet/pki/kubelet-client-current.pem`. The apiserver authorizes every request, and
  NodeRestriction applies to the kubelet's.
- **A cache per identity** (the ServiceAccount or node the apiserver resolved, learnt from the
  token's claims after a successful request) of get, list and watch answers, persisted on disk
  (bbolt in `/var/lib/2k8s-kube-api`). Identities never share entries.
- **Watches served from the cache**: one upstream watch per identity and resource selection,
  fanned out to local watchers, with bookmarks; a local watch from a resourceVersion older than
  the cache holds gets `410 Gone`, as from the apiserver.
- **Resume, else re-list, on reconnect**: each upstream watch resumes from its last
  resourceVersion; when the apiserver answers `410 Gone` (the gap is longer than its watch
  window), the selection is re-listed and the stored set replaced by the list. Either way an
  object deleted while offline leaves no row (D5), and a short outage of 10 000 edges does not
  turn into 10 000 full lists (D8).
- **Edge traffic has its own APF priority level**: a FlowSchema matching the ServiceAccounts of
  the edge DaemonSets (the clients that list all Services and EndpointSlices) puts them on a
  priority level of their own, so a reconnect storm queues behind its own share and never
  starves core controllers. Edge kubelets stay in `system:nodes`' default flow: a FlowSchema
  cannot tell an edge kubelet from a core one, and their lists are of their own node's pods.
- **JSON and protobuf** (R6): objects stored in protobuf for built-in types and JSON for custom
  resources; answered in the first type of the client's `Accept` that the type supports, as the
  apiserver does, including `PartialObjectMetadata` and `PartialObjectMetadataList`. Request
  bodies in either type are passed upstream as sent.
- **Writes pass through** while online and are never cached as answers; a failed write changes
  nothing in the cache. Offline behaviour is S7's; until then reads offline are served from the
  cache and writes fail with `503`.
- **Requests the cache does not handle** (Table output, `/proxy`, `/exec`, field selectors other
  than `metadata.name`, `metadata.namespace` and `spec.nodeName`, `resourceVersionMatch=Exact`)
  pass through online and get `503` offline.

## Capabilities

### New Capabilities

- `2k8s-edge/kube-api-cache`: what `2k8s-kube-api` caches, for whom, in which encodings, and how it
  stays consistent.

### Modified Capabilities

None until S9 points KubeEdge-era specs (`edge-node/offline-tokens`) at it.

## Impact

- `ke/2k8s-edge/kube-api`: local TLS and authentication, the cache and its store, watch fan-out,
  content negotiation (client-go's scheme for built-in types, unstructured for CRDs).
- The edge CA and its distribution: a ConfigMap reflected into the namespaces of edge pods.
- Memory and disk budget per node: measured in the tasks and set as limits in the unit.
- Acceptance invariants INV-4 (freshness), INV-9 (cache coherence), INV-10 (watch liveness)
  become this stage's live checks.
