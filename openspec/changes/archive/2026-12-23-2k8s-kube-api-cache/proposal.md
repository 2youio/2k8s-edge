# Proposal

Stage S4 of `openspec/reference/2k8s-edge/README.md` (R4, R6; decision D5). Needs S2.

## Why

Without a cache an edge node's kubelet and DaemonSets stop seeing the API whenever the tunnel is down,
and every watch crosses the WAN once per client.

## What Changes

- **`2k8s-kube-api` terminates the local connection** on `127.0.0.1:10550`, and authenticates each client: a
  bearer token, or the kubelet's client certificate. Its serving certificate is of an edge CA, which the hubs make
  (Secret and ConfigMap `2k8s-edge/2k8s-kube-api-ca`; `--kube-api-ca-namespaces` copies the ConfigMap to where the edge's
  DaemonSets run). The kubelet trusts a CA of the node's own, which is there before the node has joined.
- **Upstream with the client's own credentials** (D5): a bearer token as is; the kubelet's
  requests with the kubelet's current client certificate, read from
  `/var/lib/kubelet/pki/kubelet-client-current.pem`. The apiserver authorizes every request, and
  NodeRestriction applies to the kubelet's.
- **A cache per identity** (the ServiceAccount or node the apiserver resolved, learnt from the
  token's claims after a successful request) of get, list and watch answers, persisted on disk
  (bbolt, `/var/lib/2k8s-kube-api/cache.db`). Identities never share entries.
- **Watches served from the cache**: one upstream watch per identity and resource selection,
  fanned out to local watchers, with bookmarks; a local watch from a resourceVersion older than
  the cache holds ends with an `ERROR` event of code 410, as from the apiserver.
- **Resume, else re-list, on reconnect**: each upstream watch resumes from its last
  resourceVersion; when the apiserver answers `410 Gone` (the gap is longer than its watch
  window), the selection is re-listed and the stored set replaced by the list. Either way an
  object deleted while offline leaves no row (D5), and a short outage of 10 000 edges does not
  turn into 10 000 full lists (D8).
- **Edge traffic has its own APF priority level**: a FlowSchema matching the ServiceAccounts of
  the edge DaemonSets (the clients that list all Services and EndpointSlices) puts them on a
  priority level of their own (`deploy/apf`), so a reconnect storm queues behind its own share and never
  starves core controllers. Edge kubelets stay in `system:nodes`' default flow: a FlowSchema
  cannot tell an edge kubelet from a core one, and their lists are of their own node's pods.
- **JSON and protobuf** (R6): objects stored in protobuf for built-in types and JSON for custom
  resources; answered in the first type of the client's `Accept` that the type supports, as the
  apiserver does, including `PartialObjectMetadata` and `PartialObjectMetadataList`. Request
  bodies in either type are passed upstream as sent.
- **Writes pass through** while online and are never cached as answers; a failed write changes
  nothing in the cache. Offline, writes fail with `503`; more on that in S7.
- **Requests the cache does not handle** (Table output, `/proxy`, `/exec`, field selectors other
  than `metadata.name`, `metadata.namespace`, `spec.nodeName` of Pods and `spec.clusterIP` of Services,
  `resourceVersionMatch=Exact`) pass through online and get `503` offline.

## Capabilities

### New Capabilities

- `2k8s-edge/kube-api-cache`: what `2k8s-kube-api` caches, for whom, in which encodings, and how it
  stays consistent.

### Modified Capabilities

None.

## Impact

- `cmd/2k8s-kube-api`, `internal/kubeapi/cache`: local TLS and authentication, the cache and its store, watch fan-out,
  content negotiation (client-go's scheme for built-in types, unstructured for CRDs). client-go must be at
  least as new as the cluster: fields it does not know are dropped.
- `internal/kubeapi/serving`, `internal/castore`: the edge CA and its certificates.
- `deploy/apf`.
