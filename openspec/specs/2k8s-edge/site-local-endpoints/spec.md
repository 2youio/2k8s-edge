# 2k8s-edge/site-local-endpoints Specification

## Purpose

Which endpoints of a Service the clients of an edge node see.

## Requirements

### Requirement: Clients see only their site's endpoints
On a node in a site, `2k8s-kube-api` SHALL remove from every EndpointSlice and Endpoints object it answers, in get, list
and watch, in JSON and protobuf, each endpoint whose `zone` is not this node's site and whose
`nodeName` is not this node, and SHALL remove zone hints from those that stay. An endpoint with neither a `zone` nor a
`nodeName` SHALL stay: someone wrote it by hand, and it belongs to no other site. On a node in no site it SHALL
remove nothing, as in plain Kubernetes.

#### Scenario: Two sites
- **WHEN** a Service has endpoints on nodes in sites `a` and `b`, and kube-proxy on a node of site `a` lists its EndpointSlices
- **THEN** it gets only the endpoints in site `a`

#### Scenario: Node in no site
- **WHEN** a node with no site lists the same EndpointSlices
- **THEN** it gets all endpoints

#### Scenario: Endpoints objects
- **WHEN** a client on a node in a site reads an Endpoints object, whose addresses have a node but no zone
- **THEN** it gets only the addresses on this node, and those with no node

#### Scenario: Something outside the cluster
- **WHEN** a Service without a selector has an EndpointSlice with the address of a database, with no node and no zone
- **THEN** clients on nodes of every site get that endpoint

#### Scenario: Paginated list
- **WHEN** a client lists EndpointSlices with `limit=1`
- **THEN** every page is filtered, including pages whose first slice has no local endpoint

#### Scenario: Protobuf
- **WHEN** kube-proxy watches EndpointSlices in protobuf
- **THEN** the events it gets are filtered the same as in JSON

### Requirement: The filter is a setting of a node or a site
The node's label `edge.2you.io/site-local`, or else `siteLocal` of its `Site`, SHALL turn the filter on or off whatever the
node's site.

#### Scenario: Turned on without a site
- **WHEN** a node with no site is labelled `edge.2you.io/site-local=true`
- **THEN** it gets only endpoints on itself

#### Scenario: Turned off in a site
- **WHEN** a `Site` has `siteLocal: false`, and a node of it has no label that says otherwise
- **THEN** the node's clients get all endpoints

### Requirement: The site is the node's zone
The filter SHALL compare the `zone` of an endpoint, which Kubernetes takes from the label `topology.kubernetes.io/zone` of its node, with
this node's label `topology.2you.io/site`. So a node of a site has both labels with one value, set when it joins; the filter
SHALL NOT set them. It SHALL read this node's site from its own Node object, after a restart as last stored, and SHALL NOT watch
other Nodes.

#### Scenario: Labels at the join
- **WHEN** an edge node joins with both labels `a`, and a pod of a Service starts on it
- **THEN** nodes of site `a` see its endpoint, and nodes of other sites do not

#### Scenario: Start offline
- **WHEN** `2k8s-kube-api` starts without a way to the core
- **THEN** it filters by the site that the node had

#### Scenario: No Node watch
- **WHEN** `2k8s-kube-api` runs on a node
- **THEN** its only Node watch upstream is for its own node

### Requirement: Watches stay consistent under filtering
A watch event whose filtered object did not change SHALL NOT be sent. A slice with no endpoint
left after filtering SHALL be sent with an empty endpoint list, not as DELETED. When this node's
site changes, every cached slice that looks different for the new site SHALL be sent as MODIFIED.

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

### Requirement: The API's own Service is not filtered but replaced
The site filter SHALL NOT decide what clients see of `default/kubernetes`, in whatever site the node is and whatever turns
the filter on or off: its EndpointSlice and Endpoints have the node's own `2k8s-kube-api` as the only
endpoint, as `2k8s-edge/pod-access` says. Where that is turned off, or the Service is IPv6, the filter holds.

#### Scenario: Node in no site
- **WHEN** a client on a node in no site, which sees all endpoints, reads the EndpointSlice of `default/kubernetes`
- **THEN** it gets the node's own endpoint and none of the apiserver's
