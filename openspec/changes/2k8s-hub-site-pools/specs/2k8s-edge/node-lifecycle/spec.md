## MODIFIED Requirements

### Requirement: Sites are API objects
A site SHALL be a cluster-scoped `Site`, named as the value of `topology.2you.io/site` on its nodes, and made by an operator: `2k8s-hub` SHALL make none. Its spec SHALL hold the
site's autonomy seconds, whether site-local filtering is on, its pod CIDR range and the sizes of that range and of a node's block, and its status the counts of
nodes, Ready nodes and connected tunnels, the range in use and the condition `Ready`. Node labels SHALL override the site's values for that
node.

#### Scenario: Site status
- **WHEN** an operator runs `kubectl get sites`
- **THEN** each site shows its nodes, Ready nodes and connected tunnels, updated within a minute

#### Scenario: Autonomy per site
- **WHEN** a `Site`'s autonomy is set to 172800
- **THEN** pods bound to its nodes from then on tolerate unreachable for 172800 s, except on nodes whose own label says otherwise; pods that tolerate it for longer already keep that

#### Scenario: Typo in a label
- **WHEN** a node joins with the site `berlni`, and there is only `Site/berlin`
- **THEN** no `Site` is made, and `kubectl get sites` shows `berlin` without that node

#### Scenario: Wait for a site
- **WHEN** an installer makes a `Site` and runs `kubectl wait --for=condition=Ready site/berlin`
- **THEN** the command ends when nodes can join the site, and else the condition says why they cannot

### Requirement: Pod CIDRs come from the node's site
Unless it runs with `--pod-cidrs=none`, 2k8s-hub SHALL set `spec.podCIDR` of each new 2k8s-edge node that has none, from its `Site`'s range, or from
`--default-pod-cidr` when it is in no site, its `Site` has no range or the hub makes `IPPool`s for `Site`s, before any pod-network pod starts on it. A `Site` whose range overlaps
that of an older `Site` or an enabled Calico `IPPool` SHALL give none, and SHALL say so in its status. A podCIDR that kube-controller-manager has given SHALL stay.

#### Scenario: Node joins a site
- **WHEN** a 2k8s-edge node joins site `berlin` with range `10.65.0.0/20`
- **THEN** its `spec.podCIDR` is a /26 inside `10.65.0.0/20` not used by another node

#### Scenario: Range full
- **WHEN** a site's range has no free /26
- **THEN** the node stays without a podCIDR, and `Site/berlin` reports the range as full

#### Scenario: Range used for a pool
- **WHEN** the hub makes `IPPool`s for `Site`s, runs with `--default-pod-cidr`, and a node joins site `berlin` with the range `10.65.0.0/20`
- **THEN** its podCIDR is from the default range, and none is ever from `10.65.0.0/20`

### Requirement: Nodes can go without podCIDRs
With `--pod-cidrs=none` 2k8s-hub SHALL set no podCIDR, SHALL use a `Site`'s range for its `IPPool` only, and SHALL take the taint
`edge.2you.io/pod-cidr-pending` off every 2k8s-edge node whose `Site`, if it has a site, is `Ready`, whether or not the node has a podCIDR. It SHALL change no podCIDR that a node has.
Together with `--default-pod-cidr` it SHALL refuse to start.

#### Scenario: Node joins
- **WHEN** a node joins, with Calico's IPAM on the edge nodes and no podCIDRs from kube-controller-manager
- **THEN** it loses the taint within 10 seconds, has no podCIDR and no event about that, and its pods run

#### Scenario: Site with a range
- **WHEN** the hub makes no `IPPool`s, and the node's `Site` has a range, also one that overlaps an `IPPool`
- **THEN** the `Site` is `Ready` and the node loses the taint, and the Site's status has no allocations, no count of free blocks and no condition about the range

#### Scenario: Turned on later
- **WHEN** the hubs of a cluster whose nodes have podCIDRs get `--pod-cidrs=none`
- **THEN** those nodes keep them, and one that was waiting for a podCIDR loses the taint

#### Scenario: Both flags
- **WHEN** 2k8s-hub starts with `--pod-cidrs=none` and `--default-pod-cidr=10.200.0.0/16`
- **THEN** it ends with an error that names both flags

## ADDED Requirements

### Requirement: A new node waits for its Site
A 2k8s-edge node with a site SHALL keep the taint `edge.2you.io/pod-cidr-pending` until its `Site` exists and is `Ready`. After a minute an event on the node SHALL say what is missing.
The hub SHALL NOT put the taint back on a node that has lost it.

#### Scenario: Site made late
- **WHEN** a node joins site `berlin` before there is a `Site/berlin`, and an operator makes it 5 minutes later
- **THEN** until then the node has the taint and the event `SiteNotReady`, and it loses the taint within 10 seconds after the `Site` is `Ready`

#### Scenario: Node in no site
- **WHEN** a node joins without a site
- **THEN** it waits for no `Site`

#### Scenario: Upgrade of the hub
- **WHEN** a hub with this change begins to lead in a cluster whose nodes have sites and no `Site`s
- **THEN** no node gets a taint, and their pods go on

### Requirement: Ready says that nodes can join
The condition `Ready` of a `Site` SHALL be `True` when a node that joins now gets what the hub has to give. It SHALL be `False` when the site's `IPPool` is wanted and not as it should be,
when its range gives podCIDRs and is full or in conflict, or when the `Site` is being deleted, with the reason and a message for people.

#### Scenario: Nothing to give
- **WHEN** the hub makes no pools and gives no podCIDRs
- **THEN** a `Site` is `Ready` as soon as the hub has seen it

#### Scenario: Range full
- **WHEN** podCIDRs come from the site's range, and it has no free block
- **THEN** `Ready` is `False` with the reason `NoFreeBlock`
