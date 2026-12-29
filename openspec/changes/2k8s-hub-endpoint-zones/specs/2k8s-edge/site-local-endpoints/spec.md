## ADDED Requirements

### Requirement: Endpoints follow a node that changes its zone
When the label `topology.kubernetes.io/zone` of a 2k8s-edge node is changed, added or removed, or a node becomes a 2k8s-edge node, `2k8s-hub` SHALL have Kubernetes write the new
zone into the endpoints of the pods that run on it, without a restart of a pod. It SHALL do so by the annotation
`edge.2you.io/zones-refreshed` on their Services, and SHALL NOT write EndpointSlices.
It SHALL NOT do so for KubeEdge nodes. The times below are for up to 500 Services with wrong zones.

#### Scenario: Node joins a site
- **WHEN** a 2k8s-edge node with a running pod of a Service gets both labels of site `a`
- **THEN** within a minute the clients on the other nodes of site `a` see its endpoint, and the pod was not restarted

#### Scenario: Node leaves a site
- **WHEN** the node gets both labels of site `b` instead
- **THEN** within a minute the clients in site `a` no longer see its endpoint, and those in site `b` do

#### Scenario: KubeEdge node changes its zone
- **WHEN** a KubeEdge node gets another zone, and no 2k8s-edge node has endpoints with a wrong one
- **THEN** the hub writes to no Service

#### Scenario: Converted node
- **WHEN** a KubeEdge node whose endpoints have an old zone becomes a 2k8s-edge node
- **THEN** within a minute its endpoints have its zone

#### Scenario: Changed while no hub led
- **WHEN** the zone of a 2k8s-edge node changes while no hub runs
- **THEN** its endpoints are corrected within a minute after a hub begins to lead the controllers

#### Scenario: Kubernetes sees the label late
- **WHEN** Kubernetes still writes the old zone after the Service was annotated
- **THEN** the hub annotates it again, after growing delays

#### Scenario: It does not help
- **WHEN** an endpoint still has the wrong zone after some 10 minutes of tries
- **THEN** the hub stops, and an event on the node names the Service

#### Scenario: Slices of others
- **WHEN** an EndpointSlice that Kubernetes' own controller does not manage has another zone than its node
- **THEN** the hub does not touch its Service

#### Scenario: Nothing to correct
- **WHEN** a hub begins to lead, and all endpoints of 2k8s-edge nodes have the zones of their nodes
- **THEN** it writes to no Service

### Requirement: The hub changes nothing else of a Service
The release SHALL have an admission policy that refuses each update of a Service by `2k8s-hub` that changes anything but the annotation
`edge.2you.io/zones-refreshed`.

#### Scenario: Another change
- **WHEN** the ServiceAccount of `2k8s-hub` patches the selector, a port, a label or another annotation of a Service
- **THEN** the apiserver refuses it

#### Scenario: Hub without the rights
- **WHEN** `2k8s-hub` may not list EndpointSlices or patch Services
- **THEN** its log says so, and its other controllers work
