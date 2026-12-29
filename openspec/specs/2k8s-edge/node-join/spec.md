# 2k8s-edge/node-join Specification

## Purpose

How a host becomes an edge node, which software and identity it then has, and how it is taken out again.

## Requirements

### Requirement: A 2k8s-edge node runs the stock kubelet and containerd
An edge node SHALL run containerd, an unchanged upstream kubelet and `2k8s-kube-api`, each as a systemd
service. The kubelet SHALL use containerd through CRI and SHALL reach the API only at
`https://127.0.0.1:10550`.

#### Scenario: Fresh node
- **WHEN** `join.sh` runs on a host with containerd, for a cluster that has what `docs/requirements.md` asks for
- **THEN** `kubelet` and `2k8s-kube-api` are active, and the node is `Ready` within 5 minutes once it has a CNI config and, unless the hubs run with `--pod-cidrs=none`, a podCIDR

### Requirement: Nodes join by kubelet TLS bootstrap
The kubelet SHALL get its client certificate by CSR through the tunnel, with a bootstrap token, and SHALL rotate it
before expiry. `join.sh` SHALL NOT need any other credential of the cluster, SHALL take the token only from a file or stdin, SHALL
NOT print it, and SHALL delete its own copy of it once the node has joined.

#### Scenario: Join
- **WHEN** `join.sh` runs with a fresh bootstrap token
- **THEN** a CSR of signer `kubernetes.io/kube-apiserver-client-kubelet` for `system:node:<name>` is approved and the node registers

#### Scenario: Token expired before use
- **WHEN** `join.sh` runs with a bootstrap token that has expired
- **THEN** it fails before it starts any service, and deletes its copy of the token

#### Scenario: Certificate rotation
- **WHEN** the kubelet has renewed its client certificate
- **THEN** its requests, and the tunnel from its next connect, use the new one

#### Scenario: Joining again
- **WHEN** `join.sh` runs with a new token on a host whose kubelet certificate has expired
- **THEN** the node is back under the same Node, with the versions and the kubelet config that it had

### Requirement: Node identity and labels
A 2k8s-edge node's name, hostname override and tunnel identity SHALL be the same name, one lower-case DNS label. It SHALL
carry `capability.2you.io/edge-agent: 2k8s-edge` and the labels and taints given to `join.sh`. `2k8s-hub` SHALL give it
`node-role.kubernetes.io/edge`.

#### Scenario: Labels
- **WHEN** a node has joined with `NODE_LABELS=topology.2you.io/site=a`
- **THEN** its Node has that label, `capability.2you.io/edge-agent: 2k8s-edge` and the edge role

### Requirement: A node gets serving certificates for itself only
`2k8s-hub` SHALL approve a serving certificate of a 2k8s-edge kubelet only if the node itself asks, and only for its own
name and the `InternalIP`s of its Node. It SHALL refuse addresses and names of the apiserver, addresses of core nodes, and
loopback and link-local addresses. It SHALL leave requests of other nodes' kubelets alone.

#### Scenario: Address of a core node
- **WHEN** an edge node reports the address of a core node as its own and asks for a certificate for it
- **THEN** the request is denied, with the reason

#### Scenario: In the name of another node
- **WHEN** a node or a user asks for a serving certificate for the edge node `edge-0002`, and is not that node
- **THEN** the request is denied

### Requirement: Removing a node leaves nothing behind
When the Node of a 2k8s-edge node is deleted, the hubs SHALL close its tunnel, refuse the certificates that the host has, and
delete the node's CSRs. `join.sh reset` SHALL stop and remove the kubelet, `2k8s-kube-api`, the node's pods and their state.

#### Scenario: Remove
- **WHEN** a host is reset and its Node deleted
- **THEN** no Node or CSR with its name remains, and no hub holds a tunnel for it

#### Scenario: Host that was not reset
- **WHEN** a Node is deleted and its host connects again with the certificate it had
- **THEN** the hubs refuse it, until it is reset and joins with a new token
