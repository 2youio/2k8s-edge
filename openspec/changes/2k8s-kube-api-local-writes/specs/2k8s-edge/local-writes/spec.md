## Purpose

Some components write to the API what only their own node needs to know, and read it back. This is how such writes work during
an outage: `2k8s-kube-api` keeps them on the node, shows them, and delivers them later. Which ones is configured.

Marks: [v] checked in the source of Calico v3.33.1; [i] inferred; [?] to check.

### Use case: Calico's IPAM

A cluster uses `calico-ipam`, and its edge nodes are to give their pods addresses of the same Calico pools, also during an outage.

- **How Calico gives addresses.** A node claims a block of a pool, such as `10.50.3.0/25`, by an `IPAMBlock` with `spec.affinity: host:<node>`. For each
  pod sandbox the CNI plugin creates an `IPAMHandle` and marks an address in the block as taken; when the sandbox ends, it frees both [v].
- **What fails today.** Each of these writes gets `503` offline. Containers restart within their sandbox, but no new sandbox starts:
  not after a reboot, and not for a pod that is replaced.
- **What this changes.** The node goes on taking addresses from the block it has. After the reconnect the core gets the state of the block.

| During an outage | Then |
|---|---|
| the node reboots | each pod gets a new sandbox and an address of the node's block |
| a sandbox ends | its address is free again, also for the next pod |
| the block is full | new pods wait for a free address or for the core |
| the node has no block yet | no pod on the pod network starts, as today |
| Calico's garbage collection frees an address on the core, as its pod was deleted there | the node's version replaces that; the kubelet then stops the pod, and the address is freed |
| the Node is deleted on the core | its block may go to another node. The node overwrites nothing and reports it; its pods must be restarted |

**The preset `calico-ipam`, and why each resource is safe in it:**

| Resource | Writes kept | The node's own if | Why it is safe |
|---|---|---|---|
| `ipamblocks` | update | `spec.affinity` is `host:<node>` | with `strictAffinity` no other node takes addresses from it [v]; what the core does is free addresses of pods that it no longer has [v] |
| `ipamhandles` | create, update, delete | created on this node | the name has the sandbox's ID, or the node's name for a tunnel address [v] |

- **Not in it:** `blockaffinities` and the creation of `ipamblocks`: which node gets which block, only the core can decide. Pools and the IPAM configuration
  are not a node's.
- **Not enough alone:** the preset `calico` is needed too (`2k8s-edge/offline-writes`), and what `2k8s-edge/disconnected-operation` has of `404` and `409`.

### Setup for Calico

For most clusters `host-local` on the node's podCIDR is enough, is simpler, and works today: see `openspec/reference/calico/README.md`. For
`calico-ipam`, before the nodes' first pods:

1. **One block per node, for it alone.** This is for the whole cluster, core nodes too:

   ```yaml
   apiVersion: crd.projectcalico.org/v1
   kind: IPAMConfig
   metadata: {name: default}
   spec: {strictAffinity: true, autoAllocateBlocks: true, maxBlocksPerHost: 1}
   ```

2. **A pool with `blockSize: 25`,** recommended: 128 addresses, enough for the kubelet's default of 110 pods and the node's tunnel address. With
   the default, 26, a node has 64, and further pods are scheduled to it but wait in `ContainerCreating`; that is enough only where `maxPods` is about 60 or
   less. The size of a pool that exists cannot be changed [i], so set it when the pool is made. A /16 has 512 such blocks, one per node. A pool can be for one site:

   ```yaml
   apiVersion: crd.projectcalico.org/v1
   kind: IPPool
   metadata: {name: berlin}
   spec:
     cidr: 10.50.0.0/16 # not in the range of a Site or the cluster's podCIDRs
     blockSize: 25
     nodeSelector: topology.kubernetes.io/zone == "berlin"
     natOutgoing: true
   ```

3. **calico-node on edge nodes** as for `host-local`: through the node's `2k8s-kube-api` (`127.0.0.1:10550`), without Typha, but without `USE_POD_CIDR`.
4. **One ServiceAccount for calico-node and the CNI plugin, with the pod's own token.** `calico-kubeconfig` names the file of that token, and
   `CALICO_MANAGE_CNI` is `false`. Calico's own way asks for a token valid for 24 hours, which cannot be renewed offline [v].
5. **The CNI config** has `"ipam": {"type": "calico-ipam"}`.
6. **Both presets**, once all nodes have a version that knows `localWrites`:

   ```yaml
   enabled: [calico, calico-ipam]
   presets:
     # calico: as in deploy/node/offline-writes.yaml
     calico-ipam:
       localWrites:
         - resource: ipamblocks.crd.projectcalico.org
           verbs: [update]
           owned: {field: spec.affinity, value: "host:{node}"}
         - resource: ipamhandles.crd.projectcalico.org
           verbs: [create, update, delete]
           owned: {createdHere: true}
   ```

   Where Calico keeps its data in `projectcalico.org/v3`, that is the group in the names.
7. **Check** that each edge node has one confirmed `BlockAffinity` and has started a pod while connected.

A node that has used `host-local` is drained first: its pods' addresses are in no block.

## ADDED Requirements

### Requirement: Kept writes are configured, not built in
A preset of `offline-writes` SHALL be able to name resources, each with the verbs whose writes are kept, and with one rule for the objects that are
the node's own: a field with a given value, in which `{node}` is the node's name, or that the object was created through this node's `2k8s-kube-api`.
`2k8s-kube-api` SHALL have no such resource built in, and SHALL need no knowledge of an object's format besides the rule.

#### Scenario: Another component
- **WHEN** an administrator adds a preset for a custom resource of their own whose objects have the node's name in a field, and enables it
- **THEN** its writes are kept and delivered, with the version of `2k8s-kube-api` that the node has

#### Scenario: Not allowed
- **WHEN** a preset names Secrets or a resource of a built-in API, or two enabled presets name the same resource
- **THEN** the config is refused as a whole, and `EdgeSoftwareCurrent` says why

### Requirement: Online writes go to the apiserver unchanged
While the tunnel is up and nothing is waiting for delivery, `2k8s-kube-api` SHALL pass these writes on as any other, and the client SHALL get the
apiserver's answer. It SHALL store the object in that answer on disk before the client gets it.

#### Scenario: Outage right after a write
- **WHEN** a CNI plugin has just taken an address from the node's block, and the tunnel goes down
- **THEN** the next pod gets another address

### Requirement: Offline writes of the node's own objects are kept
While the tunnel is down, a write that a preset names, of an object that is the node's own before and after it, SHALL be answered as the apiserver
would answer it, with `409` for an old `resourceVersion`, a wrong UID or a name that exists. It SHALL be on disk before it is answered. Any other write,
one of a client whose write of that resource the apiserver has never accepted, and one of an object whose present version the node never had,
SHALL get `503`.

#### Scenario: Reboot during an outage with calico-ipam
- **WHEN** a node set up as above reboots during an outage
- **THEN** its pods start, with addresses of the node's block, and no two have the same

#### Scenario: Two writers
- **WHEN** two clients on the node read the same version of a block and both write it
- **THEN** one gets `409`, reads again, and takes another address

#### Scenario: Power loss
- **WHEN** the node loses power right after a client was told that its write is done
- **THEN** the write is there after the restart

#### Scenario: Another node's block
- **WHEN** a client writes a block whose `spec.affinity` names another node, or changes that field
- **THEN** it gets `503`

### Requirement: The node shows what it keeps
Gets and lists SHALL show kept objects to the clients that may see them by the rules of the cache, and to the one that created them, until they are
delivered. A get of a name that the node does not know SHALL get `404` if the resource's rule is that its objects are created on the node.

#### Scenario: Handle of a new sandbox
- **WHEN** the CNI plugin asks offline for the handle of a new sandbox
- **THEN** it gets `404`, creates the handle, and a get then shows it

### Requirement: Kept writes are delivered after the reconnect
Once the tunnel is back, `2k8s-kube-api` SHALL write the last state of each kept object to the apiserver, with the credentials of its writer, and SHALL
wait for new ones if it has none that are valid. Until all objects of a preset are delivered, its resources SHALL stay as they are offline. If the core's object has changed, and is the
same object and still the node's, the node's content SHALL replace it. A write with a `resourceVersion` that was given offline SHALL get `409` afterwards.

#### Scenario: Reconnect
- **WHEN** pods were started and stopped during an outage, and the tunnel comes back
- **THEN** within 1 minute the core's block has exactly the addresses that the node has given, and new writes go to the apiserver

#### Scenario: Restart before the delivery
- **WHEN** `2k8s-kube-api` restarts after the reconnect and before all is delivered
- **THEN** the rest is delivered once the writer has sent its next request

#### Scenario: Freed on the core meanwhile
- **WHEN** Calico's garbage collection has freed an address during the outage whose pod still runs on the node
- **THEN** the block has it as taken again until the pod has ended

### Requirement: Nothing of others is overwritten
If the core's object is gone, is another one, or is no longer the node's, or if the apiserver refuses the write, `2k8s-kube-api` SHALL NOT write it. It
SHALL keep the record aside, go on with the core's version, and name the object in a condition of the Node and in a metric until an administrator has dealt with it.

#### Scenario: Node deleted during the outage
- **WHEN** a node's Node was deleted during an outage and another node has its block now
- **THEN** the block is left as it is, and the Node's condition names it and says that the node's pods must be restarted

### Requirement: Lost records are not taken for none
If the file of the records is damaged or missing although there was one, `2k8s-kube-api` SHALL refuse these writes offline and say so in the Node's condition.

#### Scenario: Damaged file
- **WHEN** the file cannot be read at a start during an outage
- **THEN** new sandboxes wait instead of getting an address that may be in use

### Requirement: Only a node's own resources belong in such a preset
The documentation SHALL say that a resource is safe there only if no one else needs the write before the reconnect, and if whatever others change in the object
meanwhile may be overwritten. `2k8s-kube-api` cannot check that.

#### Scenario: Lease
- **WHEN** an administrator considers Leases of a leader election
- **THEN** the documentation says that they do not belong there: another replica takes the lead meanwhile
