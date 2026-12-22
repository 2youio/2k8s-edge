## Purpose

How the software and the settings of edge nodes are changed through the Kubernetes API, and what reports their
state.

## ADDED Requirements

### Requirement: The host is touched once
After `join.sh` has bootstrapped an edge node, every later change to its kubelet, its `2k8s-kube-api` and the kubelet's
config SHALL be made through Kubernetes objects, with no ssh, node-side tool or rerun of `join.sh`, except the repair of a
node that has no tunnel.

#### Scenario: Upgrade without ssh
- **WHEN** an operator creates an `EdgeNodeUpgrade`
- **THEN** each node installs the versions itself, and no ssh session is opened to any of them

### Requirement: Edge software is upgraded by an EdgeNodeUpgrade
An `EdgeNodeUpgrade` SHALL name a build, the versions of kubelet and `2k8s-kube-api` in it, node groups as label
selectors, a drain timeout and a per-group concurrency. 2k8s-hub SHALL upgrade the groups in
parallel and, within a group, at most that many nodes at a time: cordon, drain, set
`edge.2you.io/target-version`, wait for the node to report the version and be Ready, uncordon.
A node that fails SHALL stop its group and be listed in the status with the reason.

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
the GitHub releases of `2youio/2k8s-edge`, or an HTTPS mirror given by `--releases-url`. It SHALL install a binary only if it matches the SHA-256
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
2k8s-hub SHALL set `spec.podCIDR` of each new 2k8s-edge node that has none, from its `Site`'s range, or from
`--default-pod-cidr` when it is in no site or its `Site` has no range, before any pod-network pod starts on it. A `Site` whose range overlaps
that of an older `Site` or an enabled Calico `IPPool` SHALL give none, and SHALL say so in its status. A podCIDR that kube-controller-manager has given SHALL stay.

#### Scenario: Node joins a site
- **WHEN** a 2k8s-edge node joins site `berlin` with range `10.65.0.0/20`
- **THEN** its `spec.podCIDR` is a /26 inside `10.65.0.0/20` not used by another node

#### Scenario: Range full
- **WHEN** a site's range has no free /26
- **THEN** the node stays without a podCIDR, and `Site/berlin` reports the range as full

### Requirement: An upgrade touches only the nodes it covers
An `EdgeNodeUpgrade` that names nodes SHALL upgrade only those; one that names none SHALL upgrade every 2k8s-edge node. Each node
SHALL be in the first group that selects it. An upgrade whose groups are not valid, or that covers nodes of another one that is not complete, SHALL be
refused before any node is touched. A cordon that is not the upgrade's own SHALL stay.

#### Scenario: Named nodes
- **WHEN** an upgrade names two nodes and has three groups
- **THEN** those two nodes only are upgraded, each in its group

#### Scenario: Nodes of KubeEdge
- **WHEN** a cluster has nodes of KubeEdge too, and an upgrade names no nodes
- **THEN** they are left alone

#### Scenario: Invalid groups
- **WHEN** a group's selector is not a valid label selector
- **THEN** the `EdgeNodeUpgrade` gets condition `Invalid` naming it, and no node is cordoned

#### Scenario: Operator's cordon
- **WHEN** an operator cordoned a node before the run
- **THEN** it is upgraded and stays cordoned

#### Scenario: A node no group selects
- **WHEN** a node matches none of the selectors
- **THEN** it is upgraded in a last group with the other unselected nodes

#### Scenario: A pod without a controller
- **WHEN** a Ready node runs a pod no controller owns
- **THEN** the node is not upgraded, fails with a reason naming the pod, and is not left cordoned by the upgrade

### Requirement: Upgraded nodes carry the build label
When a node reports the target versions, 2k8s-hub SHALL set its label `2you.io/version` to the
build of the `EdgeNodeUpgrade`.

#### Scenario: Build of a node
- **WHEN** a 2k8s-edge node has been upgraded
- **THEN** `kubectl get nodes -L 2you.io/version` shows the new build

### Requirement: Stuck nodes are upgraded without a drain
A node that is not Ready but has a tunnel SHALL be cordoned, not drained, and upgraded. A node
with no tunnel SHALL be listed as pending and SHALL NOT be counted as upgraded.

#### Scenario: Kubelet down
- **WHEN** a node's kubelet has stopped and its tunnel is up
- **THEN** it is upgraded without a drain and uncordoned when it reports Ready on the target

### Requirement: An upgrade tells its result and can be stopped
The condition `Complete` SHALL become true when no node is in progress or left to start, with a reason that tells success, failed
nodes, pending nodes and a stop apart. `status.failed` SHALL list each node that was not upgraded, with its reason, also those that a
failure or a stop left untouched. Once `spec.stop` is true, 2k8s-hub SHALL start no node, and SHALL uncordon the node in
progress when it ends.

#### Scenario: Three results
- **WHEN** an upgrade covers three nodes in groups of their own, one of which fails and one of which has no tunnel
- **THEN** `Complete` is true with the reason `NodesFailed`, `status.upgraded` is 1, and the other two are in `failed` and `pending`

#### Scenario: Stopped
- **WHEN** `spec.stop` is set while a node is draining
- **THEN** no further node is cordoned, and the draining node ends uncordoned

### Requirement: Work that restarts containers takes the applications off first
With `spec.evictApplications`, 2k8s-hub SHALL also take the pods of DaemonSets off a Ready node after the drain, with a `NoExecute`
taint, whose key is a setting; those that tolerate it stay. After the work it SHALL take the taint off, and SHALL wait until the DaemonSets that were Ready there are so again and
`spec.settleTime` has passed, before it uncordons the node and starts the next one; if no DaemonSet left the node it SHALL NOT wait. Without the field it SHALL leave DaemonSets alone.

#### Scenario: DaemonSet does not come back
- **WHEN** a DaemonSet that was Ready on the node is not Ready again within the time of the node
- **THEN** the node fails with a reason that names it, and its group stops

#### Scenario: Ordinary upgrade
- **WHEN** an upgrade without the field replaces the kubelet or `2k8s-kube-api`
- **THEN** the containers on the node go on running
