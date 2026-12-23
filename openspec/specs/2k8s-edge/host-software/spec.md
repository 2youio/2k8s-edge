# 2k8s-edge/host-software Specification

## Purpose

What of a host's software an upgrade of an edge node changes: the units, containerd, runc and the settings, and how it goes back.

## Requirements

### Requirement: The files of a release change with its binaries
When a node gets another `2k8s-kube-api`, the node agent SHALL put that release's systemd units and scripts on the host. They
SHALL be covered by the sum of the binary. The node SHALL report the new versions only when it works with these files.
During a conversion the node SHALL keep the units it was given, and install those of its release after it.

#### Scenario: A unit with another flag
- **WHEN** a node is upgraded to a release whose `kubelet.service` has another flag
- **THEN** the kubelet runs with that flag when the node counts as upgraded, and no container was restarted

#### Scenario: A unit that does not work
- **WHEN** `2k8s-kube-api` does not reach the apiserver with the new units within its health timeout
- **THEN** the node runs the previous files and binaries again, without help from the core, and reports why

### Requirement: Settings of the cluster reach the nodes
The node agent SHALL apply the settings in ConfigMap `2k8s-edge/node-settings` and the CAs that the cluster publishes. It SHALL
try an address or a CA of a server before it replaces the old one, and SHALL go back when the node does not reach the
apiserver with it. It SHALL take the cluster's CA and the CA of client certificates from no object that 2k8s-hub can write.

#### Scenario: A wrong address
- **WHEN** `hub-url` names a host where no hub answers
- **THEN** each node keeps its address and its tunnel, and says why in its condition

#### Scenario: No settings
- **WHEN** a key is missing
- **THEN** the node keeps the value it has

### Requirement: containerd and runc change only when an upgrade names them
With `--containerd` or `--runc` of `upgrade-node.sh`, a node SHALL run these versions, checked against the build's sums, beside
the host's own files, which SHALL stay unchanged. Such an upgrade SHALL need `--drain` and `--evict-daemonsets`. A node whose agent cannot do it
SHALL be refused, with the reason. The agent SHALL never end a process of a container that runs, nor of another containerd namespace.

#### Scenario: Not named
- **WHEN** an upgrade names neither
- **THEN** containerd is not restarted

#### Scenario: The host's own again
- **WHEN** an upgrade names `host`
- **THEN** the node runs the containerd or runc of its host again

#### Scenario: Others use containerd
- **WHEN** containerd has containers outside the namespace `k8s.io`
- **THEN** the node fails with that reason before anything was stopped

#### Scenario: A full disk
- **WHEN** the downloads and the new version would leave less than a tenth of the file system free
- **THEN** the node fails with that reason before it downloads anything

### Requirement: containerd and runc come from their own projects
A node SHALL download containerd and runc from the GitHub releases of their own projects, or from the mirror if it has one.

#### Scenario: A mirror
- **WHEN** `releases-url` names a mirror
- **THEN** the node downloads containerd and runc from there, and nothing from GitHub

### Requirement: A node always comes back with a containerd that works
The node agent SHALL accept a new containerd only when it has started a pod sandbox. Otherwise, and after a power cut half way, it SHALL
return to the previous one without the core.

#### Scenario: The new containerd does not start
- **WHEN** the new containerd ends at its start
- **THEN** the previous one runs again, and the script ends with "failed" and the reason

#### Scenario: Pods that were started since
- **WHEN** a node goes back from containerd 2.x to 1.7
- **THEN** pods from before the change run on, those started since are started again, the condition says so, and no shim without a container stays

#### Scenario: Back to another 2.x
- **WHEN** a node goes back from containerd 2.3 to its host's own 2.2
- **THEN** all pods run on, also those that were started since

#### Scenario: Offline after the download
- **WHEN** the node loses its tunnel after the downloads
- **THEN** the change of containerd ends, or is undone, all the same

#### Scenario: Reset and revert
- **WHEN** a host is reset, or goes back to KubeEdge
- **THEN** it runs its own containerd again
