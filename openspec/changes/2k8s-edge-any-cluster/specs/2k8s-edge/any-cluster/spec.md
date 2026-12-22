## ADDED Requirements

### Requirement: No distribution is assumed
2k8s-edge SHALL work with any cluster that passes the conformance tests of one of the
supported Kubernetes minor versions, now 1.34 to 1.37, and lets the hubs run where edge nodes can reach them. The binaries SHALL
have no path, port or address of a distribution as a default.

#### Scenario: kubeadm cluster
- **WHEN** 2k8s-edge is installed on a kubeadm cluster with the manifest that all clusters get
- **THEN** an edge node joins, becomes Ready and runs pods

#### Scenario: Apiserver's address
- **WHEN** `2k8s-hub` starts without the setting of an apiserver's address
- **THEN** it uses those of the EndpointSlice `default/kubernetes`, that of its own host first, and is not ready before it has read them

### Requirement: The core reaches kubelets without apiserver flags
Where hubs run on the control plane's hosts, the apiserver SHALL reach edge kubelets by the way of
`2k8s-edge/kubelet-access`, with no flag set for it and the same manifest on every distribution.

#### Scenario: No flags
- **WHEN** 2k8s-edge is installed on a kubeadm cluster whose flags nobody changed
- **THEN** `kubectl exec`, `logs -f` and `port-forward` work on an edge node behind NAT, whose `InternalIP` is its real one

#### Scenario: Hub stopped
- **WHEN** `2k8s-hub` is removed from a host
- **THEN** its redirect rules are gone from that host

### Requirement: A port per node (option, NOT BUILT)
If this option is built and turned on, `2k8s-hub` SHALL give each edge node a kubelet port of its own from a range, in a label
that kubelets cannot write, and SHALL find the node by the port alone. It is off by default.

#### Scenario: Equal real addresses
- **WHEN** the option is on and two edge nodes have the same private address behind different NATs
- **THEN** `kubectl logs` reaches the right one of them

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
CI SHALL install a build on a kubeadm, a k3s and a MicroK8s cluster, join an edge node that is not reachable from
the core, and check a pod, a Service, exec, logs and reads during an outage.

#### Scenario: Change that breaks the join
- **WHEN** a change stops edge nodes from joining on kubeadm
- **THEN** the cluster test fails and keeps the logs of the hub, the node and the apiserver
