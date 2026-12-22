## Purpose

How a cluster with KubeEdge runs nodes of both kinds, converts nodes one at a time and back, and learns when
KubeEdge is no longer needed.

## ADDED Requirements

### Requirement: 2k8s-edge is installed beside KubeEdge
Installing 2k8s-edge on a cluster with KubeEdge SHALL keep cloudcore and every KubeEdge node running as before, and SHALL NOT
convert any node. Conversions SHALL need rights that only a manifest of their own gives.

#### Scenario: Install on a KubeEdge cluster
- **WHEN** 2k8s-edge is installed on a cluster with KubeEdge edge nodes
- **THEN** every edge node still runs edgecore and is Ready

#### Scenario: Cluster without KubeEdge
- **WHEN** an `EdgeNodeUpgrade` with `mode: Convert` is created on a cluster without KubeEdge's CRDs or without these rights
- **THEN** it gets the condition `Invalid`, and no node is touched

### Requirement: Nodes convert one at a time, on request
An `EdgeNodeUpgrade` with `mode: Convert` SHALL convert only the nodes that it names or that its groups select, at its concurrency.
For each node it SHALL drain the node, take the pods of its DaemonSets off, switch it to the kubelet and `2k8s-kube-api`
through a Job pinned to it with no ssh, and uncordon it only once it is Ready on 2k8s-edge under the same name, with its labels and taints, and
its DaemonSets are back. A node that is not Ready under KubeEdge SHALL stay pending until it is back.

#### Scenario: One node
- **WHEN** an operator creates an `EdgeNodeUpgrade` with `mode: Convert` naming only `edge-0001`
- **THEN** `edge-0001` runs 2k8s-edge and is Ready, and no other node is drained or changed

#### Scenario: Offline node
- **WHEN** a named node is offline
- **THEN** it stays a KubeEdge node, is shown pending, and converts when it comes back

#### Scenario: Another cgroup driver
- **WHEN** the containerd of a node has the cgroup driver `cgroupfs`, and the kubelet's config has `systemd`
- **THEN** the switch gives containerd the kubelet's, and a revert the old one

### Requirement: A failed switch goes back to KubeEdge
Everything that can fail before edgecore stops SHALL be tried while it runs: the downloads, their sums, the way to the hub. If the
node is not Ready as a 2k8s-edge node in time, or its host reboots half way, the host SHALL run edgecore again. A host SHALL never run both.

#### Scenario: Wrong checksum
- **WHEN** a downloaded kubelet does not match the sum that the cluster holds
- **THEN** the node fails with that reason, edgecore was not restarted, and the node is uncordoned with its DaemonSets

#### Scenario: Kubelet that does not become Ready
- **WHEN** the new node is not Ready within the time of the upgrade
- **THEN** the host runs edgecore again, and the group stops

### Requirement: A converted node has a podCIDR of 2k8s-edge
If 2k8s-hub gives podCIDRs and that of a KubeEdge node is not of the node's range, 2k8s-hub SHALL replace the Node, before the switch and
after its pods have left, by a new one with the same name, labels, annotations and taints and a free podCIDR. It SHALL do so only if the
setting `renew-pod-cidrs` allows it, and else SHALL fail the node before anything changes. A hub that is stopped between the
deletion and the creation SHALL NOT lose the Node.

#### Scenario: podCIDR of kube-controller-manager
- **WHEN** a node with the podCIDR `10.244.1.0/24` is converted in a site with the range `10.201.0.0/24`
- **THEN** its Node has another UID and a podCIDR in `10.201.0.0/24`, and its pods get addresses of it

#### Scenario: Not allowed
- **WHEN** the same node is converted without `renew-pod-cidrs: "true"`
- **THEN** it fails with that reason, and keeps its Node

### Requirement: Both kinds of node work side by side for as long as needed
While a cluster has KubeEdge nodes, KubeEdge and 2k8s-edge nodes SHALL both be Ready, and SHALL be able to run a DaemonSet from one pod
template. An `EdgeNodeUpgrade` with `mode: Upgrade` SHALL leave KubeEdge nodes alone.

#### Scenario: DaemonSet on both
- **WHEN** a DaemonSet tolerates the edge's taints and has no node selector for one kind
- **THEN** it runs on nodes of both kinds, and on a node before and after its conversion

### Requirement: Sites are the same for both kinds of node
While a cluster has KubeEdge nodes, every node of a site SHALL be in that site's NodeGroup,
whatever its agent, and every NodeGroup member SHALL carry the site and zone labels of its group.
Clients on a KubeEdge node and a 2k8s-edge node of the same site SHALL see the same endpoints.

#### Scenario: Half-converted site
- **WHEN** site `berlin` has one KubeEdge and one 2k8s-edge node, each serving an endpoint of a Service
- **THEN** kube-proxy on both nodes sees both endpoints, and no endpoint of another site

#### Scenario: NodeGroup member with no site
- **WHEN** NodeGroup `berlin` has members without labels
- **THEN** they get site and zone `berlin`, `Site/berlin` exists, and no node of `berlin` converts before

### Requirement: A converted node can be turned back while cloudcore is up
While cloudcore runs, a converted node SHALL be revertible to KubeEdge through an `EdgeNodeUpgrade` with `mode: Revert`,
with the edgecore files the conversion saved, under the same name.

#### Scenario: Revert
- **WHEN** an operator reverts `edge-0001`
- **THEN** it runs edgecore again, is Ready, and stays in its site's NodeGroup

#### Scenario: Revert that fails
- **WHEN** the node does not become Ready as a KubeEdge node in time
- **THEN** it stays a 2k8s-edge node, and the group stops

### Requirement: The cluster says when KubeEdge is no longer needed
2k8s-hub SHALL keep in ConfigMap `2k8s-edge/kubeedge-nodes` how many nodes run edgecore, may go back to it or are being switched, since when
there is none, and when it last looked. 2k8s-edge SHALL NOT remove anything of KubeEdge's.

#### Scenario: Last node converted
- **WHEN** the last KubeEdge node of a cluster has converted
- **THEN** `count` is 0 and `noneSince` has the time

#### Scenario: One KubeEdge node left
- **WHEN** one KubeEdge node is left, offline
- **THEN** `count` is 1 and `nodes` names it
