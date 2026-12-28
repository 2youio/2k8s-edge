## MODIFIED Requirements

### Requirement: Any other write is refused as a whole
A write that changes anything else besides, or has a field that `2k8s-kube-api` does not know, SHALL get `503`, and so SHALL one of another Node, of a pod of another node,
or of an object that the client has not read before. Only what `2k8s-edge/local-writes` keeps is answered otherwise.

#### Scenario: Another change in the same write
- **WHEN** a patch sets an annotation of an enabled preset, and a label
- **THEN** it gets `503`

#### Scenario: WireGuard key
- **WHEN** Felix writes a new `projectcalico.org/WireguardPublicKey`, and `calico` is enabled as in the sample
- **THEN** it gets `503`, and writes it again until the core has it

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
