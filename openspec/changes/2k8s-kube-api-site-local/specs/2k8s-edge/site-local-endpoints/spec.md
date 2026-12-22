## ADDED Requirements

### Requirement: Clients see only their site's endpoints
On a node in a site, `2k8s-kube-api` SHALL remove from every EndpointSlice and Endpoints object it answers, in get, list
and watch, in JSON and protobuf, each endpoint whose `zone` is not this node's site and whose
`nodeName` is not this node. On a node in no site it SHALL remove nothing, as in plain Kubernetes.
`edge.2you.io/site-local`, or `siteLocal` of the `Site`, SHALL turn this on or off for a node whatever
its site; a node in no site then keeps only its own endpoints.

#### Scenario: Two sites
- **WHEN** a Service has endpoints on nodes in sites `a` and `b`, and kube-proxy on a node of site `a` lists its EndpointSlices
- **THEN** it gets only the endpoints in site `a`

#### Scenario: Node in no site
- **WHEN** a node with no site lists the same EndpointSlices
- **THEN** it gets all endpoints

#### Scenario: Turned on without a site
- **WHEN** a node with no site is labelled `edge.2you.io/site-local=true`
- **THEN** it gets only endpoints on itself

#### Scenario: Paginated list
- **WHEN** a client lists EndpointSlices with `limit=1`
- **THEN** every page is filtered, including pages whose first slice has no local endpoint

#### Scenario: Protobuf
- **WHEN** kube-proxy watches EndpointSlices in protobuf
- **THEN** the events it gets are filtered the same as in JSON

### Requirement: The site is the node's zone
On edge nodes in a site `topology.kubernetes.io/zone` SHALL equal `topology.2you.io/site`. The filter SHALL read this node's site from its own Node object
and SHALL NOT watch other Nodes.

#### Scenario: Labels after install
- **WHEN** an edge node is installed into site `a`
- **THEN** both labels are `a`

#### Scenario: No Node watch
- **WHEN** `2k8s-kube-api` runs on a node
- **THEN** its only Node watch upstream is for its own node

### Requirement: Watches stay consistent under filtering
A watch event whose filtered object did not change SHALL NOT be sent. A slice with no endpoint
left after filtering SHALL be sent with an empty endpoint list, not as DELETED. When this node's
site changes, every cached slice SHALL be sent again as MODIFIED, filtered for the new site.

#### Scenario: Remote endpoint changes
- **WHEN** an endpoint in another site becomes not ready
- **THEN** local watchers get no event

#### Scenario: Node moves site
- **WHEN** this node's site changes from `a` to `b`
- **THEN** within 10 s local watchers hold only site `b` endpoints, with no re-list upstream

### Requirement: Services can opt out
A Service labelled `service.2you.io/site-local: "false"` SHALL have its slices passed unfiltered.

#### Scenario: Opt-out
- **WHEN** a Service carries the opt-out label
- **THEN** clients on every edge node see all its endpoints
