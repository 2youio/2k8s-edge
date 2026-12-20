## ADDED Requirements

### Requirement: A 2k8s-edge node runs the stock kubelet and containerd
An edge node installed by a 2k8s-edge build SHALL run containerd, the upstream kubelet
of the same minor version as the cluster's MicroK8s, and `2k8s-kube-api`, each as a systemd
service, and SHALL NOT run edgecore. The kubelet SHALL use containerd through CRI and SHALL reach
the API only at `https://127.0.0.1:10550`.

#### Scenario: Fresh node
- **WHEN** an edge host is installed by a 2k8s-edge build
- **THEN** `kubelet`, `containerd` and `2k8s-kube-api` are active, edgecore is not installed, and the node is `Ready` within 5 minutes

#### Scenario: Version skew
- **WHEN** the cluster runs MicroK8s 1.N
- **THEN** the node's kubelet reports version 1.N.x

### Requirement: Nodes join by kubelet TLS bootstrap
The installer SHALL give the kubelet a bootstrap token valid for at most 1 hour. The kubelet SHALL
get its client certificate by CSR through the tunnel, and SHALL rotate it before expiry. The
installer SHALL NOT copy any long-lived credential to the node. The bootstrap token SHALL NOT
appear in any log or trace.

#### Scenario: Join
- **WHEN** the installer runs with a fresh bootstrap token
- **THEN** a CSR of signer `kubernetes.io/kube-apiserver-client-kubelet` for `system:node:<name>` is approved and the node registers

#### Scenario: Token expired before use
- **WHEN** the installer runs with a bootstrap token older than 1 hour
- **THEN** the join fails before the kubelet starts, and says the token expired

#### Scenario: Certificate rotation
- **WHEN** the kubelet client certificate passes 80% of its life
- **THEN** the kubelet gets a new one by CSR, and the tunnel uses it from its next connect

### Requirement: Node identity and labels
A 2k8s-edge node's name, hostname override and tunnel identity SHALL be the same name. It SHALL
carry `node-role.kubernetes.io/edge`, `capability.2you.io/edge-agent: 2k8s-edge`, and every
label the installer sets on a KubeEdge edge node today.

#### Scenario: Labels
- **WHEN** a 2k8s-edge node has joined
- **THEN** it has the same labels a KubeEdge node installed with the same options has, plus `capability.2you.io/edge-agent: 2k8s-edge`

### Requirement: Both agents in one cluster while it converts
While a cluster is being converted (S9), it SHALL run KubeEdge and 2k8s-edge nodes side by side.
The edge DaemonSets SHALL run on both with one pod template, and DaemonSets that only fit one
agent SHALL select it by `capability.2you.io/edge-agent`.

#### Scenario: Mixed cluster
- **WHEN** a converting cluster has one KubeEdge and one 2k8s-edge node
- **THEN** both are `Ready`, both run calico-node-edge, coredns-edge and kube-proxy-edge-nftables, and only the KubeEdge node runs meta-v2-ghost-check

### Requirement: Removing a node leaves nothing behind
Removing a 2k8s-edge node SHALL delete its Node object and its CSRs and close its tunnel, and the
reset of the host SHALL stop and remove kubelet, `2k8s-kube-api` and their state.

#### Scenario: Remove
- **WHEN** a 2k8s-edge node is removed
- **THEN** no Node or CSR with its name remains, and no hub holds a tunnel for it
