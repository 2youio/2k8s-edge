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

A local watch that is opened after a list of the same selection, at a resourceVersion before it, SHALL get every event
since, or that `ERROR`, and never only the differences between the lists. So SHALL a watch that is already open when a
list comes, unless the apiserver has said that it no longer has the events (see the next requirement). While no upstream
watch of the selection runs, `2k8s-kube-api` SHALL begin it at the client's resourceVersion, if:

- the apiserver has just answered,
- it is not before the first set of the selection that `2k8s-kube-api` has had since it started, and
- the node's view of the objects has not changed after it.

Why not always 410:

- **Clients expect the events.** The apiserver has them, and a program that lists, acts and then watches may not handle a 410.
- **It costs only those events:** the watch is opened anyway, and an informer seldom lists again because another client of its identity did.

#### Scenario: Ten watchers
- **WHEN** ten local clients with the same identity watch Services
- **THEN** the apiserver sees one watch from this node for that identity

#### Scenario: Event latency
- **WHEN** a Service is changed in the cluster while the tunnel is up
- **THEN** every local watcher gets the event within 2 s of the apiserver

#### Scenario: Watch from before a later list
- **WHEN** a client lists, an object is created and deleted, the same selection is listed again, and the client watches from its first list
- **THEN** it gets the `ADDED` and the `DELETED` of that object

#### Scenario: Watch from before a later list, without the events
- **WHEN** the same happens, but the tunnel is down and no upstream watch of the selection was running, the apiserver has compacted the events, `2k8s-kube-api` has restarted, the node's view of the objects has changed, or the upstream watch runs already from a later resourceVersion
- **THEN** the client gets the `ERROR` of code 410, and its next list, also from the cache, has a resourceVersion it can watch from, unless the apiserver has compacted that too and does not answer lists

### Requirement: The cache holds no object the cluster has deleted
On every reconnect `2k8s-kube-api` SHALL resume each upstream watch from its last resourceVersion. If a later list is
ahead of that, it SHALL first ask, with a list of one object, whether the apiserver has reached that list, and if not,
resume from the list and end the local watches from before it with an `ERROR` of code 410. So SHALL it end them if, with
a list ahead, it has failed for more than a minute to open an upstream watch, as their clients can have that list from
the cache. On `410 Gone` it SHALL re-list the selection and replace the stored set with the list in one transaction.
From that `410` until the re-list, it SHALL send the differences to each newer list, with a bookmark of its
resourceVersion if the client asks for bookmarks, to the local watches that had outlived an earlier upstream watch or a
time without the tunnel, or had begun with the whole set. The others SHALL end with an `ERROR` of code 410, as at the
apiserver: also those opened while the apiserver did not answer though the tunnel was up. It SHALL re-list too if the
apiserver does not know the resourceVersion, and then end the local watches with that `ERROR`, unless the list has the
same resourceVersion. A failed upstream write SHALL leave the cache as it was.

#### Scenario: Short outage
- **WHEN** the tunnel is down for 30 s
- **THEN** each watch resumes without a list, and local watchers get the events missed meanwhile

#### Scenario: Outage while a list is ahead
- **WHEN** a selection is listed while it is watched, and the upstream watch breaks for less than a minute before it has caught up with that list, and the apiserver still has the events and did not go back
- **THEN** the upstream watch resumes from where it was, and no local watch ends

#### Scenario: Outage longer than the apiserver's history
- **WHEN** the tunnel comes back after the apiserver has compacted the events of the outage, ten informers with the same identity watch a selection, and no list was ahead of the upstream watch
- **THEN** the selection is listed once, and no informer has to list again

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
