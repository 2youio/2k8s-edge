# 2k8s-edge/offline-writes Specification

## Purpose

Some components, such as Calico, write to the API when they start, and fail without an answer. This is how a node with
them starts again during an outage: which writes `2k8s-kube-api` answers as done though it does not deliver them, and
how that is configured. All other writes are refused, see `2k8s-edge/disconnected-operation`.

## The calico preset

The sample config, `deploy/node/offline-writes.yaml`, has the preset `calico`, checked against the source of Calico v3.33:

| Annotation | On | Written by | Without an answer | Why it is safe not to deliver it |
|---|---|---|---|---|
| `cni.projectcalico.org/podIP` | a pod | the CNI plugin, whenever a pod gets a network or loses it | the pod does not start | Calico prefers the address in the pod's status, which the kubelet reports |
| `cni.projectcalico.org/podIPs` | a pod | the same | the same | the same |
| `cni.projectcalico.org/containerID` | a pod | the same | the same | the plugin uses it only to leave alone the annotations of a newer sandbox |
| `projectcalico.org/IPv4Address` | the Node | calico-node, when it starts and when it changes | calico-node exits | calico-node compares it with the Node every minute, and writes it again |
| `projectcalico.org/IPv6Address` | the Node | the same | the same | the same |
| `projectcalico.org/Interfaces` | the Node | the same | the same | the same |

- **Not in it:** `projectcalico.org/WireguardPublicKey` and `WireguardPublicKeyV6`. Felix writes a new key until it is told
  that it is written, and then not again: the core would keep the old key, and other nodes could not reach this one.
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
or of an object that the client has not read before.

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
The config SHALL define any number of presets by name, each with its annotations of pods and of the node, and SHALL name
those that are enabled. `2k8s-kube-api` SHALL have no preset built in, so that a new one needs no new version. Without a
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
