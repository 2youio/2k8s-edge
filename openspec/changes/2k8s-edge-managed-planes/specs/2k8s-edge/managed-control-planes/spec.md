## Purpose

What 2k8s-edge needs from, and does on, control planes that a provider runs, and the option of a kubelet port per node. Nothing of it is built.

## ADDED Requirements

### Requirement: The control plane reaches kubelets at private node addresses
NOT BUILT. On a managed control plane, each 2k8s-edge node SHALL report as its `InternalIP` a unique address that 2k8s-hub gave
it from the cluster's private node range, held on a dummy interface on the node. The provider's
network SHALL route the range to the hubs. A hub SHALL send each connection to
`<private address>:<shared kubelet port>` into that node's tunnel. No connection SHALL go to an edge's real
address. On EKS the range SHALL be in RFC 1918 or 100.64.0.0/10.

#### Scenario: logs on EKS
- **WHEN** an operator runs `kubectl logs` on a pod of a 2k8s-edge node behind NAT, in an EKS cluster
- **THEN** the logs arrive, and the node's firewall saw no inbound connection

#### Scenario: Hub lost on EKS
- **WHEN** the hub whose prefix routes a node's private address stops
- **THEN** within 2 minutes the prefix routes to a live hub, and exec on that node works again

#### Scenario: Repeated real addresses
- **WHEN** two edge nodes in different sites have the same real address
- **THEN** each has its own private address, and exec reaches the right one

### Requirement: Node identity on EKS is the Hybrid Nodes identity
On EKS, a 2k8s-edge kubelet SHALL authenticate with IAM credentials from IAM Roles Anywhere under
an access entry of type `HYBRID_LINUX`, as `system:node:<name>`. The IAM endpoints SHALL be
reached through the tunnel.

#### Scenario: NodeRestriction on EKS
- **WHEN** the kubelet of `edge-0001` in an EKS cluster tries to patch Node `edge-0002`
- **THEN** the apiserver refuses it

### Requirement: Node identity on GKE and AKS through the hub
On GKE and AKS, 2k8s-hub SHALL authenticate a kubelet by its 2k8s-edge client certificate, and
SHALL forward its requests impersonating user `system:node:<name>` and group `system:nodes`. Its
impersonation rights SHALL be limited to those users and that group. Requests carrying a pod's
token SHALL still pass through as bytes.

#### Scenario: Secret of another node's pod
- **WHEN** the kubelet of `edge-0001` in a GKE cluster asks for a Secret used only by a pod on `edge-0002`
- **THEN** the apiserver refuses it

#### Scenario: Impersonating another user
- **WHEN** 2k8s-hub's ServiceAccount tries to impersonate any user other than `system:node:*`
- **THEN** the apiserver refuses it

### Requirement: A provider is supported only once its spike passes
A managed control plane SHALL be supported only after a node with no VM behind it has been
registered there and has stayed, Ready and untouched by the provider, for 24 hours. EKS SHALL be
the first.

#### Scenario: Provider deletes the node
- **WHEN** a provider's controllers delete or taint the test node within 24 hours, and no setting stops them
- **THEN** that provider is not supported, and the reference says why

### Requirement: The provider is a setting of the hubs
2k8s-hub SHALL have the provider (`eks`, `gke` or `aks`), the private node range and the identity mode as settings, and none of them by
default. Without them the way of S3 SHALL stay.

#### Scenario: Self-managed cluster
- **WHEN** no provider is set
- **THEN** no private address is given, and kubelet access goes through the shared port of S3

### Requirement: A kubelet port per node (option)
NOT BUILT. If this option is turned on, `2k8s-hub` SHALL give each edge node a kubelet port of its own from a range, in a label
that kubelets cannot write, and SHALL find the node by the port alone. It is off by default.

#### Scenario: Equal real addresses
- **WHEN** the option is on and two edge nodes have the same private address behind different NATs
- **THEN** `kubectl logs` reaches the right one of them
