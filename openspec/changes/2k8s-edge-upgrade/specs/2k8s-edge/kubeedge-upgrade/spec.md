## ADDED Requirements

### Requirement: A KubeEdge cluster is converted by an upgrade
Upgrading a KubeEdge cluster to the first 2k8s-edge build SHALL install 2k8s-hub and keep
cloudcore running, then convert every edge node to 2k8s-edge in place, with no new cluster and no
ssh to edge nodes.

#### Scenario: Upgrade of a KubeEdge cluster
- **WHEN** a cluster with KubeEdge edge nodes is upgraded to a 2k8s-edge build
- **THEN** at the end every online edge node runs kubelet and `2k8s-kube-api`, keeps its Node name and labels, and is Ready

### Requirement: Sites are migrated before any node converts
Before the first node converts, each KubeEdge NodeGroup's members SHALL get `topology.2you.io/site`
and `topology.kubernetes.io/zone` set to the group's name, and a `Site` SHALL exist for it.

#### Scenario: NodeGroup members
- **WHEN** NodeGroup `berlin` has nodes `edge-0001` and `edge-0002`
- **THEN** both carry site and zone `berlin` and `Site/berlin` exists, before either converts

### Requirement: Nodes convert one group step at a time, drained
Conversion SHALL follow the `EdgeNodeUpgrade` groups and concurrency, drain each node first,
and uncordon it only once it is Ready on 2k8s-edge. A node that is not Ready under KubeEdge
SHALL stay pending and convert when it is back.

#### Scenario: Offline during the upgrade
- **WHEN** an edge node is offline for the whole upgrade
- **THEN** it stays a KubeEdge node, cloudcore stays up, and the node converts when it comes back

#### Scenario: Site-local during conversion
- **WHEN** half of a site's nodes are converted
- **THEN** clients on both kinds of node in that site see only that site's endpoints

### Requirement: A converted node can be turned back while cloudcore is up
While cloudcore runs, a converted node SHALL be revertible to KubeEdge through the API, with the
edgecore files the conversion saved.

#### Scenario: Revert
- **WHEN** an operator reverts a converted node
- **THEN** it runs edgecore again, Ready, with the same Node name

### Requirement: KubeEdge is removed when the last node has converted
cloudcore, iptables-manager, the KubeEdge CRDs and NodeGroups, meta-v2-ghost-check and its
alerts, and NLB ports 10000-10004 SHALL be removed by the first install or upgrade after no node
of the cluster carries an `edge-agent` other than `2k8s-edge`, and SHALL NOT be removed before.

#### Scenario: Last node converted
- **WHEN** the last KubeEdge node of a cluster has converted and the next upgrade runs
- **THEN** no KubeEdge component, CRD or NLB port remains
