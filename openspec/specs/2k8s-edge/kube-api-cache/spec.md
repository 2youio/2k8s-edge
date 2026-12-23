# 2k8s-edge/kube-api-cache Specification

## Purpose

What `2k8s-kube-api` caches on an edge node, for whom, in which encodings, and how it stays consistent with
the cluster.

## Requirements

### Requirement: Every request is authorized by the apiserver as its client
`2k8s-kube-api` SHALL send each request upstream with its client's own credentials: a bearer token
as received, or for the kubelet its current client certificate. It SHALL NOT use any credential
of its own for a client's request, and SHALL answer a request it cannot authenticate with `401`.

#### Scenario: Forbidden read
- **WHEN** a ServiceAccount without `list secrets` lists secrets through `2k8s-kube-api`
- **THEN** it gets `403` from the apiserver, and nothing is cached for it

#### Scenario: Kubelet under NodeRestriction
- **WHEN** the kubelet of `edge-0001` tries to patch the Node `edge-0002`
- **THEN** the apiserver refuses it

### Requirement: Answers are cached per identity
`2k8s-kube-api` SHALL cache get, list and watch answers per identity (ServiceAccount or node), on
disk. An identity SHALL never be answered from another identity's entries.

#### Scenario: Two ServiceAccounts
- **WHEN** ServiceAccount A has listed ConfigMaps in `kube-system` and ServiceAccount B, not allowed to, lists them while the tunnel is down
- **THEN** B gets no ConfigMap from A's entries

#### Scenario: Restart of 2k8s-kube-api
- **WHEN** `2k8s-kube-api` restarts while the tunnel is down
- **THEN** it answers from its disk cache the selections it held before the restart

### Requirement: Local watches are served from one upstream watch
For each identity and selection, `2k8s-kube-api` SHALL hold at most one upstream watch and fan its
events out to every local watcher, with bookmarks when the client asks for them. A local watch
from a resourceVersion older than the cache holds SHALL end with an `ERROR` event of code 410, as the
apiserver's.

#### Scenario: Ten watchers
- **WHEN** ten local clients with the same identity watch Services
- **THEN** the apiserver sees one watch from this node for that identity

#### Scenario: Event latency
- **WHEN** a Service is changed in the cluster while the tunnel is up
- **THEN** every local watcher gets the event within 2 s of the apiserver

### Requirement: The cache holds no object the cluster has deleted
On every reconnect `2k8s-kube-api` SHALL resume each upstream watch from its last
resourceVersion; on `410 Gone` it SHALL re-list the selection, replace the stored set with the
list in one transaction, and send local watchers the differences. A failed upstream write SHALL
leave the cache as it was.

#### Scenario: Short outage
- **WHEN** the tunnel is down for 30 s
- **THEN** each watch resumes without a list, and local watchers get the events missed meanwhile

#### Scenario: Delete while offline
- **WHEN** a Pod bound to this node is deleted in the cluster while the tunnel is down, and the tunnel comes back
- **THEN** local watchers get the DELETED event, and no later get or list returns that Pod

#### Scenario: Failed write
- **WHEN** a pod status patch fails upstream
- **THEN** the cached Pod is unchanged, and no row without a UID exists

### Requirement: JSON and protobuf
`2k8s-kube-api` SHALL answer in the first type of the client's `Accept` that the resource supports:
`application/vnd.kubernetes.protobuf` for built-in types, `application/json` for all, including
`as=PartialObjectMetadata` and `as=PartialObjectMetadataList`, and the watch-stream forms of
both. Request bodies in either type SHALL be passed upstream as sent.

#### Scenario: client-go defaults
- **WHEN** a client-go client asks `application/vnd.kubernetes.protobuf, application/json` for EndpointSlices
- **THEN** it gets protobuf, from the cache, both online and offline

#### Scenario: Custom resource
- **WHEN** the same client lists Calico `IPPool`s
- **THEN** it gets JSON

#### Scenario: Metadata-only list
- **WHEN** a client lists Pods with `Accept: application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1`
- **THEN** it gets a `PartialObjectMetadataList` with the same items as the full list

#### Scenario: Protobuf write
- **WHEN** a client creates or updates an object in protobuf
- **THEN** the body reaches the apiserver unchanged and succeeds

### Requirement: What the cache does not handle passes through
Requests the cache does not answer (Tables, proxies, unsupported selectors) SHALL pass upstream
while the tunnel is up, and SHALL get `503` with `Retry-After` while it is down.

#### Scenario: Table offline
- **WHEN** `kubectl get pods` asks for a Table while the tunnel is down
- **THEN** it gets `503`, and `kubectl get pods -o json` gets the cached list

### Requirement: Edge traffic cannot starve the core
Requests of the edge DaemonSets' ServiceAccounts SHALL be classified by an API Priority and
Fairness FlowSchema into a priority level of their own.

#### Scenario: Reconnect storm
- **WHEN** 1000 edges reconnect at once and re-list
- **THEN** requests of core controllers see no `429`
