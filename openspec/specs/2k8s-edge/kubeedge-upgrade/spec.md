# 2k8s-edge/kubeedge-upgrade Specification

## Purpose

How a cluster with KubeEdge runs nodes of both kinds for as long as their conversion takes.

## Requirements

### Requirement: 2k8s-edge is installed beside KubeEdge
Installing 2k8s-edge on a cluster with KubeEdge SHALL keep cloudcore and every KubeEdge node running as before, and SHALL NOT
convert any node. 2k8s-hub SHALL have rights on objects of KubeEdge only from a manifest of its own.

#### Scenario: Install on a KubeEdge cluster
- **WHEN** 2k8s-edge is installed on a cluster with KubeEdge edge nodes
- **THEN** every edge node still runs edgecore and is Ready

#### Scenario: Cluster without KubeEdge
- **WHEN** a cluster has not KubeEdge's CRDs, or not this manifest
- **THEN** 2k8s-hub works as elsewhere, and leaves NodeGroups alone

### Requirement: Both kinds of node work side by side for as long as needed
While a cluster has KubeEdge nodes, KubeEdge and 2k8s-edge nodes SHALL both be Ready, and SHALL be able to run a DaemonSet from one pod
template.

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
- **THEN** they get site and zone `berlin`, `Site/berlin` exists
