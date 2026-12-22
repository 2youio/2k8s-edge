## ADDED Requirements

### Requirement: No distribution is assumed
2k8s-edge SHALL work with any cluster that passes the conformance tests of one of the three
supported Kubernetes minor versions, now 1.35 to 1.37, and lets the hubs run where edge nodes can reach them. The binaries SHALL
have no path, port or address of a distribution as a default.

#### Scenario: kubeadm cluster
- **WHEN** 2k8s-edge is installed on a kubeadm cluster with the kubeadm preset
- **THEN** an edge node joins, becomes Ready and runs pods

#### Scenario: Value missing
- **WHEN** `2k8s-hub` starts without the apiserver's address
- **THEN** it ends with an error that names the setting

### Requirement: The core reaches kubelets with or without apiserver flags
`2k8s-hub` SHALL offer the egress selector where the apiserver's flags can be set, and virtual node
addresses where they cannot but hubs run on the control plane's hosts. Both SHALL reach only the
kubelet's port, with TLS from end to end.

#### Scenario: No flags
- **WHEN** a cluster's apiserver has no egress selector and the virtual addresses are on
- **THEN** `kubectl exec`, `logs -f` and `port-forward` work on an edge node behind NAT

#### Scenario: Equal real addresses
- **WHEN** two edge nodes have the same private address behind different NATs
- **THEN** each has a virtual address of its own, and `kubectl logs` reaches the right one

#### Scenario: Hub stopped
- **WHEN** `2k8s-hub` is removed from a host
- **THEN** its redirect rules and addresses are gone from that host

### Requirement: What is missing is said
`2k8s-hub` SHALL check what it needs of the cluster and report each thing that is missing where kubectl
shows it, with what stops working because of it.

#### Scenario: No signer
- **WHEN** nothing in the cluster signs kubelet client certificates
- **THEN** an event says that edge nodes cannot join and why

### Requirement: 2k8s is not needed
A release SHALL have all manifests needed to install 2k8s-edge on an existing cluster and to join an
edge node, with no part of 2k8s.

#### Scenario: Another CNI
- **WHEN** the cluster has no Calico and no `crd.projectcalico.org` resources
- **THEN** all controllers of `2k8s-hub` work, and edge pods get addresses from their node's podCIDR

### Requirement: Tested on clusters made for it
CI SHALL install a build on a kubeadm and a k3s cluster, join an edge node that is not reachable from
the core, and check a pod, a Service, exec, logs and reads during an outage.

#### Scenario: Change that breaks the join
- **WHEN** a change stops edge nodes from joining on kubeadm
- **THEN** the cluster test fails and keeps the logs of the hub, the node and the apiserver
