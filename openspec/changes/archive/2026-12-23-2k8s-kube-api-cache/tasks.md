# Tasks

## 1. Local side

- [x] 1.1 Edge CA (`2k8s-edge/2k8s-kube-api-ca`), per-node serving certificate, CA ConfigMap for the edge's DaemonSets
- [x] 1.2 Client authentication: bearer token, kubelet client certificate
- [x] 1.3 Upstream transport per client: token as is; kubelet with its current certificate, reloaded on rotation

## 2. Cache

- [x] 2.1 bbolt store per identity and selection; decoder for built-in types (protobuf) and custom resources (JSON)
- [x] 2.2 Get and list from the store, with label selectors and the field selectors of the proposal
- [x] 2.3 Upstream watch per identity and selection; fan-out; bookmarks; `410` for old resourceVersions
- [x] 2.4 Resume from resourceVersion on reconnect; on `410` re-list, replace in one transaction, diff events to local watchers
- [x] 2.5 Pass-through and `503` for what the cache does not handle
- [x] 2.6 FlowSchema and PriorityLevelConfiguration for the edge DaemonSets' ServiceAccounts (`deploy/apf`, part of `2k8s-edge-daemonsets.yaml`)

## 3. Encodings

- [x] 3.1 Content negotiation as the apiserver: protobuf, JSON, `PartialObjectMetadata(List)`, watch streams
- [x] 3.2 Request bodies passed as sent

## 4. Tests

- [x] 4.1 Unit tests of the spec's scenarios against a fake apiserver, and with client-go's informers
- [x] 4.2 Delete during a cut, reconnect, no row left (`TestDeleteWhileOffline…`)
- [x] 4.3 Differences from a real apiserver: refused and offline reads, field selectors, Tables, subresources, access reviews and watches sent to it and through `2k8s-kube-api`, online and offline; every difference is fixed or listed (`tests/apidiff`: 142 requests, in `tests/cluster/run.sh`; design C6)

## 5. On a cluster

- [x] 5.1 CI's clusters: the kubelet, kube-proxy, CoreDNS and a pod work through the cache, online, in an outage and after it

## 6. Budget

- [x] 6.1 Memory and disk on a node with a usual set of DaemonSets; set limits in the unit (`TestBudget`, design C7)
