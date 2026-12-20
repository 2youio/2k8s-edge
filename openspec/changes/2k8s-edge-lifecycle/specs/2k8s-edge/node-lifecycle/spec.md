## ADDED Requirements

### Requirement: The host is touched once
After the node installer has bootstrapped an edge node (containerd, first binaries, bootstrap
token, hub CA), every later change to its 2k8s-edge software or settings SHALL be made through
Kubernetes objects, with no ssh, node-side tool or rerun of the installer.

#### Scenario: Upgrade without ssh
- **WHEN** an operator upgrades the edge software of a cluster
- **THEN** no ssh session is opened to any edge node

### Requirement: Edge software is upgraded by an EdgeNodeUpgrade
An `EdgeNodeUpgrade` SHALL name target versions of kubelet and `2k8s-kube-api`, node groups as label
selectors, a drain timeout and a per-group concurrency. 2k8s-hub SHALL upgrade the groups in
parallel and, within a group, at most that many nodes at a time: cordon, drain, set
`edge.2you.io/target-version`, wait for the node to report the version and be Ready, uncordon.
A node that fails SHALL stop its group and be listed in the status.

#### Scenario: Two groups
- **WHEN** an `EdgeNodeUpgrade` has two groups with concurrency 1
- **THEN** one node of each group is upgraded at a time, and both groups proceed in parallel

#### Scenario: Failure
- **WHEN** a node is not Ready on the new version within the timeout
- **THEN** its group stops, the node is listed as failed in the status, and the other groups continue

#### Scenario: Offline node
- **WHEN** a node of a group has no tunnel
- **THEN** it is skipped, listed as pending, and upgraded when its tunnel is back

### Requirement: The node agent applies versions and rolls back
`2k8s-kube-api` SHALL fetch the versions named in its Node's `edge.2you.io/target-version` through
the tunnel, verify their digests against the build's, install them, restart kubelet or itself,
and report the running versions in `edge.2you.io/version` and the condition
`EdgeSoftwareCurrent`. If the new kubelet or agent does not become healthy within 5 minutes, it
SHALL restore the previous binaries and report the failure.

#### Scenario: Bad digest
- **WHEN** a fetched binary's digest does not match
- **THEN** nothing is installed and the condition says why

#### Scenario: Rollback
- **WHEN** the new kubelet fails to start
- **THEN** the previous kubelet runs again within 5 minutes and the condition is `False` with the reason

### Requirement: Kubelet settings come from the cluster
Every 2k8s-edge node's `KubeletConfiguration` SHALL come from the ConfigMap
`2k8s-edge/kubelet-config`, with per-node values from its Node's labels. A change of either SHALL
be applied by the agent within 5 minutes, without a version change.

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
- **THEN** pods bound to its nodes tolerate unreachable for 172800 s, except on nodes whose own label says otherwise

### Requirement: Pod CIDRs come from the node's site
2k8s-hub SHALL set `spec.podCIDR` of each new 2k8s-edge node from its `Site`'s range, or from the
default edge range when the node has no site, before any pod-network pod starts on it. Ranges of
different sites SHALL NOT overlap, and a site's range SHALL NOT overlap its Calico IPAM pool for
KubeEdge nodes.

#### Scenario: Node joins a site
- **WHEN** a 2k8s-edge node joins site `berlin` with range `10.65.0.0/20`
- **THEN** its `spec.podCIDR` is a /26 inside `10.65.0.0/20` not used by another node

#### Scenario: Range full
- **WHEN** a site's range has no free /26
- **THEN** the node stays without a podCIDR, and `Site/berlin` reports the range as full
