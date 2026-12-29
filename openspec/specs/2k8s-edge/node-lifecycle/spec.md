# 2k8s-edge/node-lifecycle Specification

## Purpose

How the software and the settings of edge nodes are changed through the Kubernetes API, and what reports their
state.

## Requirements

### Requirement: The host is touched once
After `join.sh` has bootstrapped an edge node, every later change to its kubelet, its `2k8s-kube-api` and the kubelet's
config SHALL be made through Kubernetes objects, with no ssh, node-side tool or rerun of `join.sh`, except the repair of a
node that has no tunnel.

#### Scenario: Upgrade without ssh
- **WHEN** a Node gets the annotation `edge.2you.io/target-version`
- **THEN** the node installs the versions itself, and no ssh session is opened to it

### Requirement: Versions come from GitHub releases and are checked
`2k8s-kube-api` SHALL download the versions named in its Node's `edge.2you.io/target-version` from
the GitHub releases of `2youio/2k8s-edge`, and of their own projects for containerd and runc, or an HTTPS mirror given by `--releases-url`. It SHALL install a binary only if it matches the SHA-256
sum the cluster holds for the build in ConfigMap `2k8s-edge/edge-artifacts`.

#### Scenario: Bad digest
- **WHEN** a fetched binary's digest does not match
- **THEN** nothing is installed and the condition says why

#### Scenario: Downloads unreachable
- **WHEN** the node reaches the hub but not GitHub
- **THEN** its versions stay as they are, its pods keep running, and the condition names the download that failed

### Requirement: The node agent applies versions and rolls back
`2k8s-kube-api` SHALL install the downloaded versions, restart kubelet or itself, and report the
running versions in `edge.2you.io/version` and the condition `EdgeSoftwareCurrent`. If the new
kubelet or agent does not become healthy within 5 minutes, it SHALL restore the previous binaries and
report the failure.

#### Scenario: Rollback
- **WHEN** the new kubelet fails to start
- **THEN** the previous kubelet is restored once the 5 minutes are over, and the condition is `False` with the reason

### Requirement: Kubelet settings come from the cluster
Every 2k8s-edge node's `KubeletConfiguration` SHALL come from the ConfigMap
`2k8s-edge/kubelet-config`, with per-node values from its Node's labels. A change of either SHALL
be applied by the agent within 5 minutes, without a version change. While the agent downloads a
new version, that MAY take until the download ends or is given up, at most 15 minutes.

#### Scenario: Cluster DNS change
- **WHEN** the cluster DNS address in the ConfigMap changes
- **THEN** each 2k8s-edge node's kubelet runs with it within 5 minutes, with no ssh

### Requirement: Sites are API objects
A cluster-scoped `Site` SHALL exist per value of `topology.2you.io/site`. Its spec SHALL hold the
site's autonomy seconds, whether site-local filtering is on and its pod CIDR range, and its status the counts of
nodes, Ready nodes and connected tunnels. Node labels SHALL override the site's values for that
node.

#### Scenario: Site status
- **WHEN** an operator runs `kubectl get sites`
- **THEN** each site shows its nodes, Ready nodes and connected tunnels, updated within a minute

#### Scenario: Autonomy per site
- **WHEN** a `Site`'s autonomy is set to 172800
- **THEN** pods bound to its nodes from then on tolerate unreachable for 172800 s, except on nodes whose own label says otherwise; pods that tolerate it for longer already keep that

### Requirement: Pod CIDRs come from the node's site
Unless it runs with `--pod-cidrs=none`, 2k8s-hub SHALL set `spec.podCIDR` of each new 2k8s-edge node that has none, from its `Site`'s range, or from
`--default-pod-cidr` when it is in no site or its `Site` has no range, before any pod-network pod starts on it. A `Site` whose range overlaps
that of an older `Site` or an enabled Calico `IPPool` SHALL give none, and SHALL say so in its status. A podCIDR that kube-controller-manager has given SHALL stay.

#### Scenario: Node joins a site
- **WHEN** a 2k8s-edge node joins site `berlin` with range `10.65.0.0/20`
- **THEN** its `spec.podCIDR` is a /26 inside `10.65.0.0/20` not used by another node

#### Scenario: Range full
- **WHEN** a site's range has no free /26
- **THEN** the node stays without a podCIDR, and `Site/berlin` reports the range as full

### Requirement: Nodes can go without podCIDRs
With `--pod-cidrs=none` 2k8s-hub SHALL set no podCIDR, SHALL use no `Site`'s range, and SHALL take the taint
`edge.2you.io/pod-cidr-pending` off every 2k8s-edge node, whether or not it has a podCIDR. It SHALL change no podCIDR that a node has.
Together with `--default-pod-cidr` it SHALL refuse to start.

#### Scenario: Node joins
- **WHEN** a node joins, with Calico's IPAM on the edge nodes and no podCIDRs from kube-controller-manager
- **THEN** it loses the taint within 10 seconds, has no podCIDR and no event about that, and its pods run

#### Scenario: Site with a range
- **WHEN** the node's `Site` has a range, also one that is full or overlaps an `IPPool`
- **THEN** the node loses the taint all the same, and the Site's status has no allocations, no count of free blocks and no condition about the range

#### Scenario: Turned on later
- **WHEN** the hubs of a cluster whose nodes have podCIDRs get `--pod-cidrs=none`
- **THEN** those nodes keep them, and one that was waiting for a podCIDR loses the taint

#### Scenario: Both flags
- **WHEN** 2k8s-hub starts with `--pod-cidrs=none` and `--default-pod-cidr=10.200.0.0/16`
- **THEN** it ends with an error that names both flags
