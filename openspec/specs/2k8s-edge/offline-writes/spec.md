# 2k8s-edge/offline-writes Specification

## Purpose

Some components, such as Calico, write to the API when they start, and fail without an answer. This is how a node with
them starts again during an outage: which writes `2k8s-kube-api` answers as done though it does not deliver them, and
how that is configured. All other writes are refused, see `2k8s-edge/disconnected-operation`.

## Why not all writes are answered as done

`200` says that the core has the write: its client goes on, and does not repeat it. If it never gets there, nothing fails
on the node, and no log tells. What would break if every write got `200` offline:

| Write | What the client then does | What breaks |
|---|---|---|
| Felix's WireGuard key, `projectcalico.org/WireguardPublicKey` and `WireguardPublicKeyV6` | has published its new key, and does not write it again | the node's encrypted traffic with other nodes, also after the reconnect |
| Calico's own IPAM: an address is taken from a block | gives the address to a pod | the block still has it as free, so the next pod can get the same address |
| Leader election: a Lease is renewed | goes on as the leader | the Lease expires on the core, and another replica leads too: two at a time |
| Create or update of an object, such as an application's own state | takes it as stored | it is lost. Read again, the object is missing or old; a controller that waits for its write to show repeats it without end |
| Delete | takes the object as gone, and cleans up after it | the object is still there after the reconnect, with nothing behind it |
| A write that the apiserver would refuse: no right to it, invalid, or made from an old version | goes on | the refusal is never heard. Only the apiserver has the rules, the webhooks and the present version |
| A create whose answer is the point: a token, a certificate, a review of rights | uses the answer | there is none to give: only the core can sign or decide |

With `503` each of them knows that the write is not done, and can repeat it, wait or step down.

**Felix's key in detail,** checked against the source of Calico v3.33, for clusters with WireGuard on:

1. The node reboots during an outage. The WireGuard device is gone, and the private key with it, so Felix makes a new pair.
2. Felix writes the public key to the Node. After an error it tries again every 2 to 4 seconds; after a `200` it drops the key from what it has to write.
3. After the reconnect the core has the key of before the reboot, and so have all other nodes. They cannot exchange encrypted
   traffic with this one until Felix writes its key again, such as after its next restart.

calico-node's addresses and interfaces, which are in the preset, are not like that: it compares them with the Node every minute.

So a write is answered as done only if somebody has checked that its loss does no harm, and named its annotations in a preset.

## The calico preset

The sample config, `deploy/node/offline-writes.yaml`, has the preset `calico`, checked against the source of Calico v3.33:

| Annotation | On | Written by | Without an answer | Why it is safe not to deliver it |
|---|---|---|---|---|
| `cni.projectcalico.org/podIP` | a pod | the CNI plugin, whenever a pod gets a network or loses it | the pod does not start | Calico prefers the address in the pod's status, which the kubelet reports |
| `cni.projectcalico.org/podIPs` | a pod | the same | the same | the same |
| `cni.projectcalico.org/containerID` | a pod | the same | the same | the plugin uses it only to leave alone the annotations of a newer sandbox, and the garbage collection of `calico-ipam` only while the pod's status has no address |
| `projectcalico.org/IPv4Address` | the Node | calico-node, when it starts and when it changes | calico-node exits | calico-node compares it with the Node every minute, and writes it again |
| `projectcalico.org/IPv6Address` | the Node | the same | the same | the same |
| `projectcalico.org/Interfaces` | the Node | the same | the same | the same |

- **In detail:** who reads each of them, and what they get, is in the [Calico reference](../../../reference/calico/README.md#why-ignored-writes-are-safe).
- **Not in it:** `projectcalico.org/WireguardPublicKey` and `WireguardPublicKeyV6`. Felix writes a new key until it is told
  that it is written, and then not again, [as above](#why-not-all-writes-are-answered-as-done).
- **What stays behind:** the core keeps the `containerID` of before the outage until the pod's network is set up or taken
  away again. If the pod is deleted before that, Calico may keep its endpoint until the pod has ended, and not longer.
- **What it needs:** pods with addresses from the node's podCIDR (`host-local` with `usePodCidr`), as Calico's own IPAM
  writes more than annotations; and no Typha, as calico-node's Tiers must have been read through the node's
  `2k8s-kube-api`.
- **Not enough alone:** calico-node also needs the `404` and the `409` of `2k8s-edge/disconnected-operation`, which has its case of
  both. They need no config.

## Requirements

### Requirement: Writes of enabled presets are answered as done offline
While the tunnel is down, `2k8s-kube-api` SHALL answer a write as done if it changes only annotations that an enabled
preset has for this node, or for the pods of this node. It SHALL NOT store it, show it to any client, or deliver it later.
An update and each kind of patch but server-side apply SHALL be answered so, of the object and of its status; a JSON patch
if each operation adds, replaces or removes annotations.

#### Scenario: Reboot during an outage with Calico
- **WHEN** a node with the preset `calico` reboots during an outage and has other network interfaces since
- **THEN** its pods start and reach each other, and calico-node becomes ready and stays up

#### Scenario: Not shown
- **WHEN** a component has been told that its annotation of a pod is written, and a client on the node gets the pod while the tunnel is still down
- **THEN** the pod has the annotations it had before

#### Scenario: Reconnect with Calico
- **WHEN** the tunnel is back
- **THEN** the Node has its present addresses and interfaces within 3 minutes, written by calico-node

### Requirement: Any other write is refused as a whole
A write that changes anything else besides, or has a field that `2k8s-kube-api` does not know, SHALL get `503`, and so SHALL one of another Node, of a pod of another node,
or of an object that the client has not read before. Only what `2k8s-edge/local-writes` keeps is answered otherwise.

#### Scenario: Another change in the same write
- **WHEN** a patch sets an annotation of an enabled preset, and a label
- **THEN** it gets `503`

#### Scenario: WireGuard key
- **WHEN** Felix writes a new `projectcalico.org/WireguardPublicKey`, and `calico` is enabled as in the sample
- **THEN** it gets `503`, and writes it again until the core has it

### Requirement: Any client but the kubelet
The answer SHALL be the same for every client whose token is good and that has read the object: whether it may write it,
only the apiserver knows. The kubelet SHALL get `503`.

#### Scenario: Client without the right to write
- **WHEN** a client that may read a pod of this node, but not write it, writes only annotations of an enabled preset while the tunnel is down
- **THEN** it is answered as if done, and nothing changes for anyone

### Requirement: Presets are configured
The config SHALL define any number of presets by name, each with any of these: annotations of pods and of the node, `localWrites`, the resources whose writes are kept, and `refreshLists`, those whose
lists are read again after a client's own write (both `2k8s-edge/local-writes`). It SHALL name those that are enabled. `2k8s-kube-api` SHALL have no preset built in, so that a new one needs no new version. Without a
config no write SHALL be answered as done.

```yaml
enabled: [calico, mine]
presets:
  calico: {podAnnotations: [cni.projectcalico.org/podIP], nodeAnnotations: [projectcalico.org/Interfaces]} # and the others
  mine: {nodeAnnotations: [example.com/address]}
```

#### Scenario: Preset of one's own
- **WHEN** an administrator adds a preset to the config, and enables it
- **THEN** its writes are answered as done, with the version of `2k8s-kube-api` that the node has

#### Scenario: Several presets
- **WHEN** several presets are enabled
- **THEN** a write may change annotations of any of them

#### Scenario: Not enabled
- **WHEN** the config has a preset that is not enabled
- **THEN** its writes get `503`

### Requirement: The config reaches the nodes
`offline-writes` in ConfigMap `2k8s-edge/node-settings` SHALL be the config of all nodes. `OFFLINE_WRITES` of a join or of a
conversion from KubeEdge SHALL name a file with it, which counts until the ConfigMap has one.

#### Scenario: Changed in the cluster
- **WHEN** `offline-writes` changes
- **THEN** the connected nodes restart `2k8s-kube-api` with it, and the others once they connect

#### Scenario: Wrong in the cluster
- **WHEN** `offline-writes` enables a preset that it does not define, or has an unknown field or an annotation that cannot exist
- **THEN** the nodes keep the config they have, and `EdgeSoftwareCurrent` says why

#### Scenario: Wrong at a join
- **WHEN** the file of `OFFLINE_WRITES` is wrong in such a way
- **THEN** the join ends before it changes anything

### Requirement: Only safe annotations belong in a preset
The documentation SHALL say that an annotation is safe in a preset only if its writer repeats the write until the apiserver
has it, or if nobody needs the value. `2k8s-kube-api` cannot check that: the value of any other is lost.

#### Scenario: New preset
- **WHEN** an administrator reads the sample config or the README to write a preset
- **THEN** both say when an annotation is safe
