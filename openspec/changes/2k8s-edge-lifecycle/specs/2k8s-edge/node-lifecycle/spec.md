## ADDED Requirements

### Requirement: The host is touched once
After the node installer has bootstrapped an edge node (containerd, first binaries, bootstrap
token, hub CA), every later change to its 2k8s-edge software or settings SHALL be made through
Kubernetes objects, with no ssh, node-side tool or rerun of the installer, except the repair of a
node that has no tunnel.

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

### Requirement: Versions come from GitHub releases and are checked
`2k8s-kube-api` SHALL download the versions named in its Node's `edge.2you.io/target-version` from
the GitHub releases of `2youio/2k8s-edge`. It SHALL install a binary only if it matches the SHA-256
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
- **THEN** the previous kubelet runs again within 5 minutes and the condition is `False` with the reason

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

### Requirement: The rolling 2k8s upgrade drives EdgeNodeUpgrade
The cluster, pool and host upgrade runs SHALL upgrade 2k8s-edge nodes through an
`EdgeNodeUpgrade` built from the cluster's `node_groups` and `drain_timeout`, and SHALL keep the
group, drain and cordon rules of `edge-node/node-upgrade`. A run that names nodes SHALL upgrade
only those nodes.

#### Scenario: Pool upgrade
- **WHEN** a pool upgrade names two nodes and the cluster has three groups
- **THEN** the `EdgeNodeUpgrade` upgrades those two nodes only, each in its group

#### Scenario: Invalid groups
- **WHEN** a group's selector is not a valid label selector
- **THEN** the `EdgeNodeUpgrade` gets condition `Invalid` naming it, and no node is cordoned

#### Scenario: Operator's cordon
- **WHEN** an operator cordoned a node before the run
- **THEN** it is upgraded and stays cordoned

#### Scenario: A node no group selects
- **WHEN** a node matches none of the cluster's selectors
- **THEN** it is upgraded in a last group with the other unselected nodes

#### Scenario: A pod without a controller
- **WHEN** a Ready node runs a pod no controller owns
- **THEN** the node is not upgraded, fails with a reason naming the pod, and is not left cordoned by the upgrade

### Requirement: Upgraded nodes carry the build label
When a node reports the target versions, 2k8s-hub SHALL set its label `2you.io/version` to the
build of the `EdgeNodeUpgrade`, so that the provisioning API reads it as for other nodes.

#### Scenario: Version in the API
- **WHEN** a 2k8s-edge node has been upgraded
- **THEN** its host's `attachment.version` in the API is the new build

### Requirement: Stuck nodes are upgraded without a drain
A node that is not Ready but has a tunnel SHALL be cordoned, not drained, and upgraded. A node
with no tunnel SHALL be listed as pending and SHALL NOT be counted as upgraded.

#### Scenario: Kubelet down
- **WHEN** a node's kubelet has stopped and its tunnel is up
- **THEN** it is upgraded without a drain and uncordoned when it reports Ready on the target

### Requirement: Runs report each host and can stop the upgrade
The upgrade run SHALL report each host it targets as succeeded or failed to `/webhook/nodes`,
from the `EdgeNodeUpgrade` status and the nodes' `2you.io/version`: a pending node is failed with
a reason saying it had no tunnel. When the run is cancelled or times out, its `finally` SHALL set
`spec.stop`; 2k8s-hub SHALL then start no node and SHALL uncordon the node in progress when it ends.

#### Scenario: Results by host
- **WHEN** a run upgrades three nodes, one of which fails and one of which has no tunnel
- **THEN** its results list one host succeeded and two failed, each with its reason

#### Scenario: Cancelled run
- **WHEN** a run is cancelled while a node is draining
- **THEN** no further node is cordoned, and the draining node ends uncordoned

### Requirement: Mixed clusters upgrade both kinds of node
While a cluster has KubeEdge and 2k8s-edge nodes (S9), an upgrade run SHALL upgrade its KubeEdge
nodes as before and its 2k8s-edge nodes through an `EdgeNodeUpgrade`, with the same groups.

#### Scenario: Half-converted cluster
- **WHEN** a cluster upgrade runs with ten KubeEdge and ten 2k8s-edge nodes
- **THEN** all twenty are upgraded, and each host is reported once
