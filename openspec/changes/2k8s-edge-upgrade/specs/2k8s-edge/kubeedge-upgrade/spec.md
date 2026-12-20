## ADDED Requirements

### Requirement: Upgrading a KubeEdge cluster adds 2k8s-edge beside KubeEdge
Upgrading a KubeEdge cluster to a 2k8s-edge build SHALL install 2k8s-hub, the egress selector and
the 2k8s-edge CRDs, SHALL keep cloudcore and every KubeEdge node running as before, and SHALL NOT
convert any node.

#### Scenario: Upgrade of a KubeEdge cluster
- **WHEN** a cluster with KubeEdge edge nodes is upgraded to a 2k8s-edge build
- **THEN** 2k8s-hub runs on every core node, every edge node still runs edgecore and is Ready, and exec and logs work on all of them

### Requirement: Nodes convert one at a time, on request
An `EdgeNodeUpgrade` in conversion mode SHALL convert only the nodes it names, by name or by
selector, at its concurrency. For each node it SHALL drain the node, switch it to kubelet and
`2k8s-kube-api` through a Job pinned to it with no ssh, and uncordon it only once it is Ready on
2k8s-edge under the same Node name, labels and taints. A node that is not Ready under KubeEdge
SHALL stay pending until it is back.

#### Scenario: One node
- **WHEN** an operator creates an `EdgeNodeUpgrade` in conversion mode naming only `edge-0001`
- **THEN** `edge-0001` runs 2k8s-edge and is Ready, and no other node is drained or changed

#### Scenario: Offline node
- **WHEN** a named node is offline
- **THEN** it stays a KubeEdge node, is shown pending, and converts when it comes back

### Requirement: Both kinds of node work side by side for as long as needed
While a cluster has KubeEdge nodes, KubeEdge and 2k8s-edge nodes SHALL both be Ready, run the
edge DaemonSets from one pod template, and give operators exec, logs, port-forward and metrics.
KubeEdge nodes SHALL keep today's node upgrade, and new nodes SHALL join as 2k8s-edge. Further
cluster upgrades SHALL keep this.

#### Scenario: Cluster upgrade while mixed
- **WHEN** a cluster with both kinds of node is upgraded to a later build
- **THEN** both kinds stay Ready, and cloudcore is still running

#### Scenario: New node in a mixed cluster
- **WHEN** a new edge node joins a mixed cluster
- **THEN** it joins as 2k8s-edge

### Requirement: Sites are the same for both kinds of node
While a cluster has KubeEdge nodes, every node of a site SHALL be in that site's NodeGroup,
whatever its agent, and every NodeGroup member SHALL carry the site and zone labels of its group.
Clients on a KubeEdge node and a 2k8s-edge node of the same site SHALL see the same endpoints.

#### Scenario: Half-converted site
- **WHEN** site `berlin` has one KubeEdge and one 2k8s-edge node, each serving an endpoint of a Service
- **THEN** kube-proxy on both nodes sees both endpoints, and no endpoint of another site

#### Scenario: NodeGroup member with no site
- **WHEN** the cluster is upgraded and NodeGroup `berlin` has members without labels
- **THEN** they get site and zone `berlin` before any node of `berlin` converts, and `Site/berlin` exists

### Requirement: A converted node can be turned back while cloudcore is up
While cloudcore runs, a converted node SHALL be revertible to KubeEdge through an `EdgeNodeUpgrade`,
with the edgecore files the conversion saved, under the same Node name.

#### Scenario: Revert
- **WHEN** an operator reverts `edge-0001`
- **THEN** it runs edgecore again, is Ready, and stays in its site's NodeGroup

### Requirement: KubeEdge is removed only after the last KubeEdge node
cloudcore, iptables-manager, the KubeEdge CRDs and NodeGroups, meta-v2-ghost-check and its
alerts, and NLB ports 10000-10004 SHALL be removed by the first install or upgrade after no node
of the cluster carries an `edge-agent` other than `2k8s-edge`, and SHALL NOT be removed before.

#### Scenario: Last node converted
- **WHEN** the last KubeEdge node of a cluster has converted and the next upgrade runs
- **THEN** no KubeEdge component, CRD or NLB port remains

#### Scenario: One KubeEdge node left
- **WHEN** one KubeEdge node is left, offline
- **THEN** the upgrade keeps every KubeEdge component
