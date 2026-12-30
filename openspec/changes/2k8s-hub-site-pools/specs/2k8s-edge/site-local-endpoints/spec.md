## MODIFIED Requirements

### Requirement: The site is the node's zone
The filter SHALL compare the `zone` of an endpoint, which Kubernetes takes from the label `topology.kubernetes.io/zone` of its node, with
this node's label `topology.2you.io/site`. So a node of a site has both labels with one value; the filter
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

## ADDED Requirements

### Requirement: The hub sets the zone from the site
`2k8s-hub` SHALL give each 2k8s-edge node with the label `topology.2you.io/site` a zone of the same value, whatever zone it had. A new node SHALL have it before it loses
the taint `edge.2you.io/pod-cidr-pending`. When the site label is taken off, the hub SHALL take off the zone that it has set. It SHALL NOT change the zone of a node that was in no site.

#### Scenario: One label at the join
- **WHEN** a node joins with `topology.2you.io/site=a` alone
- **THEN** it has the zone `a` before a pod of the pod network starts on it, and nodes of site `a` see the endpoints there

#### Scenario: Node goes to another site
- **WHEN** the site label of a node is changed from `a` to `b`
- **THEN** its zone is `b`, and its endpoints follow as in "Endpoints follow a node that changes its zone"

#### Scenario: Node leaves its site
- **WHEN** the site label of a node is taken off, and the hub had set its zone
- **THEN** the zone goes too

#### Scenario: Node in no site
- **WHEN** a node without a site has the zone `us-east-1a`
- **THEN** it keeps it
