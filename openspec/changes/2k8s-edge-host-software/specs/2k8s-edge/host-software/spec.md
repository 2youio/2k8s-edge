## ADDED Requirements

### Requirement: The files of a release change with its binaries
When a node gets another `2k8s-kube-api`, the node agent SHALL put that release's systemd units and scripts on the host. They
SHALL be covered by the sum of the binary. The node SHALL report the new versions only when it works with these files.
During a conversion the node SHALL keep the units it was given, and install those of its release after it.

#### Scenario: A unit with another flag
- **WHEN** a node is upgraded to a release whose `kubelet.service` has another flag
- **THEN** the kubelet runs with that flag when the node counts as upgraded, and no container was restarted

#### Scenario: A unit that does not work
- **WHEN** `2k8s-kube-api` does not reach the apiserver with the new units within its health timeout
- **THEN** the node runs the previous files and binaries again, without help from the core, and is in `status.failed`

### Requirement: Settings of the cluster reach the nodes
The node agent SHALL apply the settings in ConfigMap `2k8s-edge/node-settings` and the CAs that the cluster publishes. It SHALL
try an address or a CA of a server before it replaces the old one, and SHALL go back when the node does not reach the
apiserver with it. It SHALL take the cluster's CA and the CA of client certificates from no object that 2k8s-hub can write.

#### Scenario: A wrong address
- **WHEN** `hub-url` names a host where no hub answers
- **THEN** each node keeps its address and its tunnel, and says why in its condition

#### Scenario: No settings
- **WHEN** a key is missing
- **THEN** the node keeps the value of its join

### Requirement: containerd and runc change only when an upgrade names them
With `spec.versions.containerd` or `spec.versions.runc`, a node SHALL run these versions, checked against the build's sums, beside
the host's own files, which SHALL stay unchanged. Such an upgrade SHALL need `evictApplications`. A node whose agent cannot do it
SHALL be pending, with the reason.

#### Scenario: Not named
- **WHEN** an upgrade names neither
- **THEN** containerd is not restarted

#### Scenario: Others use containerd
- **WHEN** containerd has containers outside the namespace `k8s.io`
- **THEN** the node fails with that reason before anything was stopped

### Requirement: A node always comes back with a containerd that works
The node agent SHALL accept a new containerd only when it has started a pod sandbox. Otherwise, and after a power cut half way, it SHALL
return to the previous one without the core.

#### Scenario: The new containerd does not start
- **WHEN** the new containerd ends at its start
- **THEN** the previous one runs again, the node is in `status.failed` with the reason, and its group stops

#### Scenario: Offline after the download
- **WHEN** the node loses its tunnel after the downloads
- **THEN** the change of containerd ends, or is undone, all the same

#### Scenario: Reset and revert
- **WHEN** a host is reset, or goes back to KubeEdge
- **THEN** it runs its own containerd again
