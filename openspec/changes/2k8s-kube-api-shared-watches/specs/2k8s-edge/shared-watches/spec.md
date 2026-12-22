## ADDED Requirements

### Requirement: Sharing is opt-in, by resource
`2k8s-kube-api` SHALL share watches between identities only for the resources listed under
`sharedResources` in ConfigMap `2k8s-edge/kube-api-config`, each by group, version and resource. With
no ConfigMap or an empty list it SHALL behave as without this capability. A changed list SHALL take
effect without a restart.

#### Scenario: Default
- **WHEN** ConfigMap `kube-api-config` does not exist and three ServiceAccounts on a node watch Services
- **THEN** the apiserver sees three watches of Services from the node, one as each ServiceAccount

#### Scenario: Listed custom resource
- **WHEN** `ippools.crd.projectcalico.org/v1` is listed and two ServiceAccounts, both allowed to, watch IPPools
- **THEN** the apiserver sees one watch of IPPools from the node, and both clients get every event

#### Scenario: Resource taken off the list
- **WHEN** EndpointSlices are removed from the list while clients watch them
- **THEN** each client goes on with a watch under its own identity and misses no event, or is told to list again

### Requirement: The apiserver authorizes every client of a shared watch
Before serving a client from a shared set, and at least every 5 minutes while it is served,
`2k8s-kube-api` SHALL have the apiserver confirm, with that client's own credentials, that it may
`list` and `watch` the resource in the scope it asked for. A client that is refused SHALL get nothing
from the shared set, and its open watches of it SHALL end.

#### Scenario: Client without the right
- **WHEN** Services are shared and a ServiceAccount without `list services` lists or watches them
- **THEN** it gets `403`, and no Service

#### Scenario: Right in one namespace
- **WHEN** a ServiceAccount may read Services in `tenant-a` only
- **THEN** it gets the Services of `tenant-a` from the shared set, and `403` for all namespaces

#### Scenario: Right revoked
- **WHEN** the RoleBinding of a client with an open shared watch is deleted while the tunnel is up
- **THEN** its watch ends within 5 minutes, and the watches of the other clients go on

### Requirement: Sharing adds no rights
The shared watch SHALL use the credentials of a client that may read the whole resource.
`2k8s-kube-api` SHALL NOT hold read rights of its own for it. When that client can no longer be used,
the watch SHALL move to another such client and resume from its last `resourceVersion`. When there is
none, every client SHALL be served under its own identity.

#### Scenario: Holder leaves
- **WHEN** the pod whose credentials the shared watch uses is deleted, and another client may read the whole resource
- **THEN** the watch goes on with that client's credentials, and local watchers miss no event

#### Scenario: Nobody may read everything
- **WHEN** a resource is listed and every client on the node may read it in one namespace only
- **THEN** nothing is shared, and each client has its own watch

### Requirement: A shared set answers as the apiserver would
Each client's namespace, label and field selectors SHALL be applied to the shared set, and the events
of its watch SHALL be those the apiserver would send for its request. A get or list without a
`resourceVersion` SHALL still go to the apiserver as the client while the tunnel is up.

#### Scenario: Object leaves a selector
- **WHEN** a client watches Services with the label selector `app=web`, and the label is removed from one of them
- **THEN** the client gets a `DELETED` event for it

#### Scenario: Newest state
- **WHEN** a client creates a Service and then lists Services with no `resourceVersion`
- **THEN** the list has the new Service

### Requirement: Secrets are never shared
`2k8s-kube-api` SHALL NOT share `secrets`, whatever the list says. An entry it does not accept SHALL
be logged and counted in a metric, and SHALL NOT affect the other entries.

#### Scenario: Secrets listed
- **WHEN** the list names `secrets` and `services`
- **THEN** Services are shared, every client reads Secrets under its own identity, and the metric of refused entries is 1

### Requirement: Offline, a client keeps what it was last allowed
While the tunnel is down, a client SHALL be served from a shared set only if the apiserver's last
answer for that client and scope was that it is allowed.

#### Scenario: Never allowed
- **WHEN** a ServiceAccount that has never read Services on this node lists them while the tunnel is down
- **THEN** it gets `503`, though the shared set holds Services
