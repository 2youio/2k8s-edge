## Purpose

How a site gets the Calico `IPPool` that its nodes take their addresses from: made from the `Site`, with a range that is given or chosen, and removed with it.

## ADDED Requirements

### Requirement: Settings for all sites are in one ConfigMap
`2k8s-hub` SHALL read the settings for all sites from the ConfigMap `2k8s-edge/site-settings`, key `sites`, and SHALL use a change within a minute, without a restart. Without the
ConfigMap, or with `pools` not set in it, it SHALL make no `IPPool`. A change of a default size, of the range for all
sites or of the reserved ranges SHALL NOT change a site that has its pool. A change of a field in `ipPool` SHALL go to the pools that are there, too.

#### Scenario: No ConfigMap
- **WHEN** a cluster has `Site`s, and no ConfigMap `site-settings`
- **THEN** the hub writes no `IPPool`, and the ranges of `Site`s are used as before this change

#### Scenario: Pools turned off
- **WHEN** the ConfigMap is deleted while `Site/berlin` has a pool
- **THEN** the pool stays, `Site/berlin` stays `Ready`, new nodes can join it, and no podCIDR comes from its range

#### Scenario: Other default
- **WHEN** the default `nodeCIDRMaskSize` is changed from 26 to 25
- **THEN** a `Site` made after that gets a pool with `blockSize: 25`, and the pools that are there stay as they are

#### Scenario: Other mode
- **WHEN** `vxlanMode` in `ipPool` is changed from `Always` to `CrossSubnet`
- **THEN** within a minute the pool of each `Site` has `CrossSubnet`

#### Scenario: Wrong settings
- **WHEN** the ConfigMap has an unknown field, or a `podCIDR` that is not an IPv4 range
- **THEN** pools stay as they are, no new one is made, and the condition `IPPoolReady` of each `Site` without a pool names the field

### Requirement: A Site has its own IPPool
With `pools: calico` the hub SHALL keep one `IPPool` for each `Site`, named as the `Site`. It SHALL have the site's range, `blockSize` from the site's `nodeCIDRMaskSize`, a
`nodeSelector` for the site's nodes, and the other fields from `ipPool` in the settings. If somebody changes or deletes the pool, the hub SHALL put it back with the same range.

#### Scenario: New site
- **WHEN** an operator makes `Site/berlin` with `podCIDR: 10.65.0.0/20`
- **THEN** within 10 seconds `IPPool/berlin` has `cidr: 10.65.0.0/20`, `blockSize: 26` and `nodeSelector: topology.2you.io/site == 'berlin'`, and the `Site` is `Ready`

#### Scenario: Larger blocks
- **WHEN** the `Site` has `nodeCIDRMaskSize: 25`
- **THEN** its pool has `blockSize: 25`

#### Scenario: Pool deleted by hand
- **WHEN** somebody deletes the pool of a `Site`
- **THEN** the hub makes it again within a minute, with the range that it had

#### Scenario: Block size that Calico does not take
- **WHEN** a `Site` has `nodeCIDRMaskSize: 16`
- **THEN** it gets no pool, and `IPPoolReady` is `False` and says that Calico needs 20 to 32

### Requirement: A free range is chosen
For a `Site` without `podCIDR` the hub SHALL choose the lowest free range of the length `podCIDRMaskSize`, inside the range for sites from the settings. It SHALL write the choice into
the status before it makes the pool, and SHALL NOT change it afterwards. Without a range for sites it SHALL choose none.

#### Scenario: First free range
- **WHEN** sites may use `10.64.0.0/10`, `10.64.0.0/20` is reserved, a pool has `10.64.16.0/20`, and a `Site` is made without a range
- **THEN** `status.podCIDR` and its pool have `10.64.32.0/20`

#### Scenario: Larger site
- **WHEN** a `Site` without a range has `podCIDRMaskSize: 18`
- **THEN** it gets a free /18

#### Scenario: Two at once
- **WHEN** two `Site`s without a range are made at the same time
- **THEN** they get different ranges

#### Scenario: Status lost
- **WHEN** the status of a `Site` with a chosen range is emptied, and its pool is there
- **THEN** the hub writes the range of the pool into the status again, and chooses no other

#### Scenario: Nothing free
- **WHEN** no range of that length is free
- **THEN** the `Site` has no pool, and `IPPoolReady` is `False` with the reason `NoFreeRange`

#### Scenario: No range for sites
- **WHEN** the settings have no `podCIDR`, and a `Site` has none
- **THEN** `IPPoolReady` is `False` with the reason `NoRange`, and the message says that one of the two is needed

### Requirement: A range overlaps nothing
The hub SHALL make no pool with a range that overlaps another `IPPool`, the range of an older `Site`, `--default-pod-cidr`, a reserved range, a node's podCIDR or a node's `InternalIP`,
or that is outside of the range for sites, if the settings have one. `IPPoolReady` SHALL then be `False` and name what is in the way. The hub SHALL look again within a minute.

#### Scenario: Overlap with a pool
- **WHEN** a `Site` has `podCIDR: 10.65.0.0/20`, and an `IPPool` of somebody else has `10.65.0.0/16`
- **THEN** no pool is made, and the reason is `Overlap` with the name of that pool

#### Scenario: The way is free again
- **WHEN** that pool is deleted
- **THEN** within a minute the `Site` has its pool and is `Ready`

#### Scenario: Outside
- **WHEN** sites may use `10.64.0.0/10`, and a `Site` has `podCIDR: 10.200.0.0/20`
- **THEN** no pool is made, and the reason is `OutsideRange`

### Requirement: The range and the block size stay
Once a `Site` has a range in its status, the apiserver SHALL refuse a change of its `podCIDR` to another range, and each change of its `nodeCIDRMaskSize` that differs from
the one in the status. While `IPPoolReady` is `False` and the status has no range, it SHALL accept a change of both: nodes in the site keep the `Site` from being made again.

#### Scenario: Other range
- **WHEN** an operator sets `podCIDR: 10.70.0.0/20` in a `Site` for which the hub has chosen `10.64.32.0/20`
- **THEN** the apiserver refuses it with a message that names the range

#### Scenario: The choice written down
- **WHEN** the operator sets `podCIDR: 10.64.32.0/20` in that `Site`
- **THEN** it is accepted, and nothing changes

#### Scenario: Wrong block size put right
- **WHEN** a `Site` with a node and `podCIDR: 10.80.0.0/19` has the reason `PoolDiffers`, because the pool with that range has `blockSize: 25`, and the operator sets `nodeCIDRMaskSize: 25`
- **THEN** it is accepted, and the hub takes the pool over

### Requirement: A pool made by hand is taken over
If an `IPPool` has exactly the `podCIDR` of a `Site`, the hub SHALL take it over, whatever its name, when its other fields are what the hub would set. It SHALL only add its label.
If a field differs, it SHALL leave the pool as it is, and `IPPoolReady` SHALL name the fields.

#### Scenario: The same pool
- **WHEN** a pool `edge-berlin` with nodes on it has the range, block size and node selector of `Site/berlin`
- **THEN** the hub labels it, `status.ipPool` is `edge-berlin`, the `Site` is `Ready`, and no pod loses its address

#### Scenario: Other block size
- **WHEN** the pool has `blockSize: 25`, and the `Site` has the default
- **THEN** the pool stays as it is, and `IPPoolReady` is `False` with the reason `PoolDiffers` and the field `blockSize`

### Requirement: A Site goes after its nodes
A deleted `Site` SHALL stay, with its pool, until no node has its label. Then the hub SHALL disable the pool, SHALL delete it once no address of it is in use, and SHALL let the `Site` go.
Addresses of nodes that are no longer in the cluster SHALL count for 15 minutes after the deletion of the `Site`. The condition `Ready` SHALL be `False` and say what it waits for.

#### Scenario: Site with nodes
- **WHEN** `Site/berlin` is deleted while two nodes are in it
- **THEN** its pool stays enabled, their pods go on, new pods get addresses, and the condition names the nodes

#### Scenario: Empty site
- **WHEN** the last node leaves, and no address of the pool is in use
- **THEN** the pool and the `Site` are gone within a minute

#### Scenario: A node comes back
- **WHEN** a node gets the label of the site while its pool is disabled for the deletion
- **THEN** the hub enables the pool again

#### Scenario: Without pools
- **WHEN** a `Site` without a pool is deleted, and no node has its label
- **THEN** it is gone at once

### Requirement: The hub changes only pools of Sites
The release SHALL have the rights for pools in a manifest of its own. An admission policy SHALL refuse each write of an `IPPool` by `2k8s-hub` that is not for a pool with the label
`edge.2you.io/site`, except the one that adds this label and changes nothing else.

#### Scenario: Pool of somebody else
- **WHEN** the ServiceAccount of `2k8s-hub` deletes or changes an `IPPool` without that label
- **THEN** the apiserver refuses it

#### Scenario: Without the rights
- **WHEN** the settings have `pools: calico`, and that manifest is not applied
- **THEN** `IPPoolReady` is `False` and says which right is missing, and the hub's other controllers work
