## MODIFIED Requirements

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

## ADDED Requirements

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
