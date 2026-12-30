## MODIFIED Requirements

### Requirement: Sites are the same for both kinds of node
While a cluster has KubeEdge nodes, every node of a site SHALL be in that site's NodeGroup,
whatever its agent, and every NodeGroup member SHALL carry the site and zone labels of its group.
Clients on a KubeEdge node and a 2k8s-edge node of the same site SHALL see the same endpoints.

#### Scenario: Half-converted site
- **WHEN** site `berlin` has one KubeEdge and one 2k8s-edge node, each serving an endpoint of a Service
- **THEN** kube-proxy on both nodes sees both endpoints, and no endpoint of another site

#### Scenario: NodeGroup member with no site
- **WHEN** NodeGroup `berlin` has members without labels
- **THEN** they get site and zone `berlin`, and no `Site` is made

## ADDED Requirements

### Requirement: A converted node waits for its Site
A KubeEdge node with a site that becomes a 2k8s-edge node SHALL keep the taint `edge.2you.io/pod-cidr-pending` until its `Site` exists and is `Ready`, as a new node does.

#### Scenario: Site made before
- **WHEN** `Site/berlin` has taken over the pool that the KubeEdge nodes of `berlin` use, and one of them is converted
- **THEN** the node loses the taint, and its pods get addresses of the same pool

#### Scenario: Site forgotten
- **WHEN** a node of site `berlin` is converted, and there is no `Site/berlin`
- **THEN** the node keeps the taint, an event says that the `Site` is missing, and the node goes on once it is made
