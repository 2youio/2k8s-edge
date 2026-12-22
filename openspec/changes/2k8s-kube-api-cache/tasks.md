# Tasks

## 1. Local side

- [ ] 1.1 Edge CA (`2k8s-edge/2k8s-kube-api-ca`), per-node serving certificate, CA ConfigMap for edge pods
- [ ] 1.2 Client authentication: bearer token, kubelet client certificate
- [ ] 1.3 Upstream transport per client: token as is; kubelet with its current certificate, reloaded on rotation

## 2. Cache

- [ ] 2.1 bbolt store per identity and selection; decoder for built-in types (protobuf) and custom resources (JSON)
- [ ] 2.2 Get and list from the store, with label selectors and the field selectors of the proposal
- [ ] 2.3 Upstream watch per identity and selection; fan-out; bookmarks; `410` for old resourceVersions
- [ ] 2.4 Resume from resourceVersion on reconnect; on `410` re-list, replace in one transaction, diff events to local watchers
- [ ] 2.5 Pass-through and `503` for what the cache does not handle
- [ ] 2.6 FlowSchema and PriorityLevelConfiguration for the edge DaemonSets' ServiceAccounts, applied by the core install

## 3. Encodings

- [ ] 3.1 Content negotiation as the apiserver: protobuf, JSON, `PartialObjectMetadata(List)`, watch streams
- [ ] 3.2 Request bodies passed as sent

## 4. Tests

- [ ] 4.1 Unit tests against envtest's apiserver: each scenario of the spec
- [ ] 4.2 Ghost test: delete during a cut, reconnect, no row left (the AT-C10-D6 case)
- [ ] 4.3 Conformance: refused and offline reads, field selectors, Tables, subresources, access reviews and watches sent to a real apiserver and through `2k8s-kube-api`, online and offline; every difference is fixed or listed

## 5. Live check on dev

- [ ] 5.1 Every edge DaemonSet works through the cache on a 2k8s-edge node; kube-proxy and coredns-edge use protobuf
- [ ] 5.2 Run the acceptance invariants INV-4, INV-9, INV-10 against a 2k8s-edge node (the suite is ported in S9; a minimal harness change here if needed)

## 6. Budget

- [ ] 6.1 Memory and disk on a node with the full set of edge DaemonSets; set limits in the unit
- [ ] 6.2 Upstream traffic on reconnect, and the apiserver's watch window on k8s-dqlite (C3)
