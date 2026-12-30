# Calico on edge nodes: use cases

Every case in which Calico needs something of 2k8s-edge, and the spec that has it. The specs count; this page lists the cases, and has the setup and the reasons in one place.
Checked against the source of Calico v3.33 and, where the table says so, in `tests/cluster/run.sh --with calico` and `--with calico-ipam`, which CI runs.
Calico is optional: 2k8s-edge works without it ([`any-cluster`](../../specs/2k8s-edge/any-cluster/spec.md)).

[offline]: ../../specs/2k8s-edge/disconnected-operation/spec.md
[writes]: ../../specs/2k8s-edge/offline-writes/spec.md
[local]: ../../specs/2k8s-edge/local-writes/spec.md

## A node starts again during an outage

calico-node and the CNI plugin do more with the API when they start than when they run. All of these are needed together.

| # | Calico | Without the core | Spec | State |
|---|---|---|---|---|
| 1 | calico-node reads its Node, pools, policies and configuration | the cache answers, for each identity what it has read before | [`kube-api-cache`](../../specs/2k8s-edge/kube-api-cache/spec.md), [`disconnected-operation`: Pods keep API reads][offline] | built, tested |
| 2 | it looks for `kubeadm-config`, Rancher's `full-cluster-state` and KubeVirt's migrations, which most clusters do not have | the apiserver's `404` is repeated | [`disconnected-operation`: Why a 404 is repeated][offline] | built, tested |
| 3 | it creates its Tiers without asking whether they exist | `409`, as online | [`disconnected-operation`: Why a create is answered with 409][offline] | built, tested |
| 4 | the CNI plugin writes a pod's address and container ID to the pod's annotations | answered as done with the preset `calico`, not delivered | [`offline-writes`: The calico preset][writes] | built, tested |
| 5 | calico-node writes the node's addresses and interfaces to the Node's annotations | the same; calico-node writes them again after the reconnect | [`offline-writes`: The calico preset][writes] | built, tested |
| 6 | Felix writes a new WireGuard key | `503`, so that Felix repeats it until the core has it. Encrypted traffic with other nodes waits for that | [`offline-writes`: Why not all writes are answered as done][writes] | built |
| 7 | pods with `host-local` get addresses of the node's podCIDR | needs no write | [`disconnected-operation`: A node restarts without the core][offline] | built, tested |
| 8 | pods with `calico-ipam` get addresses of the node's block, by writes to the API | kept on the node, shown and delivered later, with the preset `calico-ipam` | [`local-writes`][local], [design](../../changes/archive/2026-12-28-2k8s-kube-api-local-writes/design.md) | built, tested. Without the preset no new sandbox starts offline |
| 8a | the CNI plugin finds the node's blocks by a list of `BlockAffinity` objects at each start of a pod | it gets the last list stored. With `refreshLists` in the preset `calico-ipam` that one has a block claimed just before the outage. A claim itself gets `503` | [`local-writes`: A client's lists have what it has written][local] | built, tested |
| 9 | calico-node and the CNI plugin need a token | the kubelet mounts the last one again; its default lifetime is a year. Calico's own `install-cni` and token refresher ask for one of 24 hours instead, which nobody can give or renew offline: see the setup | [`disconnected-operation`: The kubelet gets the last issued token offline][offline] | built, tested with the setup below |

## While connected, and in the cluster

| # | Calico | 2k8s-edge | Spec or doc | State |
|---|---|---|---|---|
| 10 | its clients read custom resources, which exist as JSON only | the cache serves them as any other | [`kube-api-cache`: JSON and protobuf](../../specs/2k8s-edge/kube-api-cache/spec.md) | built |
| 11 | enabled `IPPool`s are Calico's to give addresses from | `2k8s-hub` gives no podCIDRs from a `Site` range that overlaps one, and says so. A disabled pool may cover the range, for Calico to route it. Or `2k8s-hub` makes [a pool for each `Site`](../../../docs/install.md#a-calico-ippool-for-each-site) | [`node-lifecycle`: Pod CIDRs come from the node's site](../../specs/2k8s-edge/node-lifecycle/spec.md) | built |
| 12 | pods with addresses outside of the podCIDR, as from a pool, use `kubernetes.default` | the node knows them by its routes | [`pod-access`: Pods reach the API as kubernetes.default](../../specs/2k8s-edge/pod-access/spec.md) | built |
| 13 | the same pods are called by the apiserver, as webhooks are | not reached through the hub, which knows edge pods by podCIDR | [`pod-access`: The apiserver reaches pods on edge nodes](../../specs/2k8s-edge/pod-access/spec.md) | not possible |
| 14 | Calico on core nodes | does not mind edge nodes that it does not run on. 2k8s-edge makes no routes between pods of core and edge | [`docs/requirements.md`](../../../docs/requirements.md) | |

## Which IPAM

| | `host-local` on the podCIDR | `calico-ipam` |
|---|---|---|
| New sandboxes offline | yes | with the preset `calico-ipam` |
| Addresses from | the `Site`'s range, or kube-controller-manager's | Calico's pools, one for each `Site` if `2k8s-hub` makes them |
| Addresses per node | the podCIDR | those of its blocks; none is claimed offline. `blockSize: 25` recommended |
| Needs of the rest of the cluster | nothing | `strictAffinity`, and either `maxBlocksPerHost: 1` or `leakGracePeriod: 720h` |
| The apiserver reaches edge pods (`pod-ranges`) | yes | no |
| `calicoctl ipam`, reservations, fixed addresses by annotation | no | yes |
| If the Node is deleted during an outage | the podCIDR may go to another node. The hub refuses this one until it is reset and joins again | the same with the block |

Both give new sandboxes their addresses during an outage. Marks below: [v] checked, in Calico's source or in a cluster; [i] inferred.

## Setup

An example of the DaemonSet and the CNI config is `tests/cluster/calico.yaml`, with `host-local`; its token has a lifetime of its own, for the test only.

### For both

1. **A DaemonSet of calico-node for edge nodes,** apart from the core's, with `KUBERNETES_SERVICE_HOST=127.0.0.1`, `KUBERNETES_SERVICE_PORT=10550` and the CA
   of `2k8s-kube-api`. No Typha: calico-node must read the Tiers through the node's cache itself.
2. **One ServiceAccount for calico-node and the CNI plugin, with the pod's own token.** Set `CALICO_MANAGE_CNI=false`, and give `install-cni` no ServiceAccount token, or it
   stops when it cannot ask for one offline. Write `calico-kubeconfig` yourself, with a `tokenFile` that is a copy of the pod's token, kept current. Leave that token its
   default lifetime (`expirationSeconds: 3607`), which is a year.
3. **The presets,** before the first outage: [`deploy/node/README.md`](../../../deploy/node/README.md#calico-and-others-that-write-when-they-start).
4. Each node must have started calico-node and a pod once while connected.

### With calico-ipam

Needs a version of `2k8s-kube-api` with `localWrites` and `refreshLists` on all nodes first. A node that has used `host-local` is drained before: its pods' addresses are in no block.

1. **Only the owner of a block takes addresses from it.** This is for the whole cluster, core nodes too:

   ```yaml
   apiVersion: crd.projectcalico.org/v1
   kind: IPAMConfig
   metadata: {name: default}
   spec: {strictAffinity: true, autoAllocateBlocks: true}
   ```

2. **No block is taken from a node that is only offline.** kube-controllers takes a block that is empty on the core from a node that has another one, after `leakGracePeriod`, by default
   15 minutes [v]. Offline the node may have filled it. So let a node have several blocks, and make that period longer than the longest outage:

   ```sh
   kubectl patch kubecontrollersconfigurations.crd.projectcalico.org default --type merge \
       -p '{"spec": {"controllers": {"node": {"leakGracePeriod": "720h"}}}}'
   ```

   It counts from when the block became empty, which may be before the outage [v]. Leaked addresses stay taken for as long, in the whole cluster. Not `0`: that turns their garbage
   collection off. Or set `maxBlocksPerHost: 1` in the `IPAMConfig`: a node's only block is not taken. But core nodes get only one as well,
   and with the default block size, 26, that is 64 addresses for a node: more pods wait in `ContainerCreating`. So only where all pools have blocks for all pods of a node.

3. **A pool with `blockSize: 25`:** 128 addresses, for the kubelet's default of 110 pods and the node's tunnel address; the default, 26, has 64. Set it when the pool is made.
   For sites `2k8s-hub` can [make the pools](../../../docs/install.md#a-calico-ippool-for-each-site): then set `nodeCIDRMaskSize: 25` in `site-settings`. By hand, a pool can be for one site, and a site can have several:

   ```yaml
   apiVersion: crd.projectcalico.org/v1
   kind: IPPool
   metadata: {name: berlin}
   spec:
     cidr: 10.50.0.0/16 # not in the range of a Site or the cluster's podCIDRs
     blockSize: 25
     nodeSelector: topology.2you.io/site == "berlin"
     natOutgoing: true
   ```

   **How large:** a block per node, and some spare for nodes that take a second one, as when leaked addresses fill the first. A /20 has 32 blocks of this size, for about 25 nodes;
   a /16 has 512.

4. **The CNI config** has `"ipam": {"type": "calico-ipam"}`, and calico-node no `USE_POD_CIDR`.
   No podCIDRs are needed: with [`--pod-cidrs=none`](../../../docs/requirements.md#control-plane) `2k8s-hub` gives none. Then **kube-proxy** must not go by them, or it does not
   start. Nor should it else: with `detectLocalMode: NodeCIDR`, as in `2k8s-edge-daemonsets.yaml`, it takes the pods for clients from outside. In its config:

   ```yaml
   detectLocalMode: InterfaceNamePrefix
   detectLocal: {interfaceNamePrefix: cali}
   ```

   Restart its pods then. Keep the change in a kustomization: the manifest of the next release has `NodeCIDR` again.

5. **Both presets:** `enabled: [calico, calico-ipam]`. `calico-ipam` is:

   ```yaml
   calico-ipam:
     localWrites:
       - resource: ipamblocks.crd.projectcalico.org
         verbs: [update]
         owned: {field: spec.affinity, value: "host:{node}"}
         ifLost: restart the node's pods that have addresses of this block
       - resource: ipamhandles.crd.projectcalico.org
         verbs: [create, update, delete]
         owned: {createdHere: true}
     refreshLists: [blockaffinities.crd.projectcalico.org]
   ```

6. **In a cluster without a DaemonSet `calico-node` in `kube-system`,** as when only edge nodes have Calico: set `migration: {policyNameMigrator: Disabled}` beside `node` in the
   `KubeControllersConfiguration`. Else kube-controllers wait for that DaemonSet, and free no leaked address until it is there [v].
7. **Check** that each edge node has a confirmed `BlockAffinity`, one in each pool that its pods use: offline it cannot claim one. It knows a new block at once; only if the outage begins
   within the claim do new pods of that pool wait for the reconnect.

**What new sandboxes get offline,** as after a reboot. The whole list is in [`local-writes`: Use case][local].

| The node | New sandboxes |
|---|---|
| has a block with free addresses | start. The old sandbox of a pod frees its address first, also offline, so that repeated reboots do not fill the block [v] |
| has only full blocks: more than 128 addresses in use, or leaked | wait for a free address or for the core |
| has no block in the pool that the pod must use | wait for the core |
| has sandboxes from before the presets were enabled | start, but the old addresses cannot be freed offline: each such pod takes a second one [i]. So drain the node before |

### With host-local

1. calico-node has `USE_POD_CIDR=true`, and the CNI config `"ipam": {"type": "host-local", "subnet": "usePodCidr"}`.
2. The preset `calico` alone: `enabled: [calico]`.

## Why ignored writes are safe

With the preset `calico`, six annotations are answered as done, and then dropped: not stored, not shown, not delivered. That would be a lie if somebody relied on them. Each of
them is only a copy of something that the node still has, and which gets to the core by another way:

| Annotation | Who reads it | Offline | After the reconnect |
|---|---|---|---|
| pod: `cni.projectcalico.org/podIP`, `podIPs` | Felix and kube-controllers, **only if the pod's status has no address** [v]. Calico writes them because the kubelet reports the status later | Felix on the node sees the address in the pod's status: the kubelet's report, which `2k8s-kube-api` shows although the core does not have it yet | the kubelet repeats its report until the core has it, within a minute. From then on nobody reads the annotations |
| pod: `cni.projectcalico.org/containerID` | the CNI plugin, when a sandbox ends: is the pod's endpoint that of a newer sandbox? [v] | it reads the ID of before the outage, and at most leaves annotations alone that it could have cleared. It takes down the network and frees the address in any case [v] | the same, until the next sandbox writes it |
| | the garbage collection of `calico-ipam`: is this address one of a sandbox that has been replaced? **Only if the pod's status has no address** [v] | it does not run on the node | it frees nothing before `leakGracePeriod` is over, and asks the apiserver once more before it does [v]. The status is there after a minute |
| Node: `projectcalico.org/IPv4Address`, `IPv6Address`, `Interfaces` | calico-node of other nodes, to reach this one | nobody can reach it by them: other nodes hear nothing of it anyway | calico-node compares them with the Node every minute, and writes what differs [v] |

- **Nothing on the node believes the write.** The writer goes on; whoever reads the object gets it as it was. So no two clients see different things.
- **Nothing is lost that nobody else has.** The address is in the sandbox and in the kubelet's report, the interfaces are the host's.
- **Nothing old is written later.** As nothing is queued, no value of the outage can overwrite a newer one.
- **The answer is only for a write of these alone,** to this Node or a pod of this node. With any other change in it, the write gets `503` as a whole.

Where one of these does not hold, a write must not be in such a preset: Felix does not repeat its WireGuard key once it is told that it is written (case 6), and an
address taken from a block exists nowhere else (case 8). Therefore that one is kept.

## Why kept writes are safe, and why there is nothing to merge

With the preset `calico-ipam`, blocks and handles are changed on the node and delivered later. In general such a queue ends in conflicts: two sides change one object, and
nobody can say who is right. Here there is one side.

**During the outage no address is given twice:**

- **Only this node takes addresses from its blocks,** as `strictAffinity` keeps all others out [v]. And only the core can say which node gets a block, so the node claims none offline.
- **The node starts from the newest version.** The answer to each online write is on disk before the CNI plugin gets it, so an address taken a moment before the outage is known.
- **Two pods that start at once do not collide.** The node checks the `resourceVersion` as the apiserver does: the second gets `409`, reads again, and takes another address.
- **A crash forgets nothing.** A write is on disk before it is answered. A pod does not start with an address that is not recorded.

**After the reconnect there is nothing to merge:**

| Object | What the node did | What the core can have done | Result |
|---|---|---|---|
| a handle | created it, changed it, deleted it | deleted it, if its pod is gone there | the name has the ID of a sandbox, so no other node has one of that name. What the node did counts; one that it has not touched stays deleted |
| a block | took and freed addresses | **only freed** some: the garbage collection, for pods that the core no longer has [v] | the node's content replaces the core's as a whole |

- **Why the node's content is right:** which addresses are in use is a fact of the node's sandboxes. The core only concludes it, from pods and their status, which are old after an outage.
  To take over an address that the core has freed would be wrong: its pod may still run. If the pod is gone on the core, the kubelet stops it.
  Its address is freed then, or, if the core has deleted its handle, by the next garbage collection, after `leakGracePeriod` [v].
- **A `409` at the delivery is no conflict.** It says that the garbage collection has changed the block meanwhile. The node reads it again, sees that it is still its own, and writes again.
- **The switch has no gap.** An object stays on the node until it is delivered. A write in between is delivered next; one with a version of the outage gets `409` afterwards, and is repeated.
- **Also blocks that nobody wrote offline are compared,** as the core may have freed the address of a pod that still runs.

**So a conflict means that the block is no longer the node's.** Calico does that by itself in one case only: the node has several blocks, one is empty on the core, and
`leakGracePeriod` is over (step 2 of the setup). Otherwise somebody has given the block away by hand. The node then overwrites nothing: it goes on with the core's version, and its condition
`EdgeLocalWritesDelivered` names the block. Restart the pods with addresses of it, as another node may use them now. What
the node freed in that block during the outage stays taken until the garbage collection [v]. If the Node itself was deleted, there is no delivery at all: the hub
refuses the machine until it is reset and joins again, without its old pods.
