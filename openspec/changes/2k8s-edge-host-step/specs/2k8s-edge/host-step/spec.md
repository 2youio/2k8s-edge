## ADDED Requirements

### Requirement: An upgrade runs the owner's host step on each node in its turn
When an `EdgeNodeUpgrade` names a revision in `spec.hostStep`, 2k8s-hub SHALL run the pod of PodTemplate
`2k8s-edge-host/host-step` as a Job on each node, after the drain and before it sets the target versions, in the order and
concurrency of the groups. It SHALL set the target versions only when the step has succeeded.

#### Scenario: Two nodes in a group
- **WHEN** a group with concurrency 1 has two nodes and the upgrade has a host step
- **THEN** the step and the versions of the first node end before the second node is cordoned

#### Scenario: Not Ready, with a tunnel
- **WHEN** a node with a tunnel is not Ready and does not run the target versions
- **THEN** it gets the versions first, and the step when it is Ready

### Requirement: A failed step fails the node and stops its group
A step that fails, or does not end within `nodeTimeout`, SHALL fail its node. The status SHALL give the step's termination
message or the end of its log as the reason. The node's versions SHALL stay as they are, the node SHALL be uncordoned as after any
failure, and its group SHALL start no further node.

#### Scenario: The step fails
- **WHEN** the step ends with an exit code other than 0 and the last line `nft: unknown table`
- **THEN** the node is in `status.failed` with a reason that has this line, it keeps its versions, and its group stops

#### Scenario: The pod does not start
- **WHEN** the image of the step cannot be pulled until `nodeTimeout`
- **THEN** the reason names the image error

### Requirement: A node is done with both the versions and the step
With a host step, a node SHALL count as upgraded only when it runs the target versions and 2k8s-hub has noted the revision on
it. The note SHALL be one that a node cannot write. A node that already has both SHALL only get the build label.

#### Scenario: Only the host parts change
- **WHEN** an upgrade has the versions that the nodes run, and a new revision
- **THEN** the step runs on each node in its turn, and the kubelet is not restarted

#### Scenario: Only the host parts change, without a drain
- **WHEN** such an upgrade has `hostStep.withoutDrain`
- **THEN** the step runs on each node in its turn, and no node is cordoned and no pod evicted

#### Scenario: Nothing changes
- **WHEN** a node has the versions and the revision of an upgrade to a new build
- **THEN** it is not cordoned, no Job runs, and it gets the label of the build

#### Scenario: The versions fail after the step
- **WHEN** the step has succeeded and the new kubelet does not start
- **THEN** the node fails, and the next upgrade with the same revision does not run the step there again

### Requirement: Only the template of the asked revision runs
2k8s-hub SHALL NOT run the step while the template's revision is not the one of the upgrade, and the status SHALL say so.
Without the template or the rights for it, an upgrade with a host step SHALL be refused with the condition `Invalid`.

#### Scenario: Newer template
- **WHEN** a node that was pending comes back after the template has got another revision
- **THEN** no step runs for the old upgrade

### Requirement: Offline nodes are pending
A node without a tunnel SHALL be pending and SHALL get the step in its turn once its tunnel is back.

#### Scenario: Offline node
- **WHEN** a node is offline during the upgrade and comes back later
- **THEN** the step runs before its versions change

### Requirement: The hub can run nothing but the template
Admission SHALL refuse each Job of 2k8s-hub in the namespace of the host step whose pod differs from the template in
anything but the node, the tolerations, the priority, the time limit and the documented annotations. The rights for host
steps SHALL be in a manifest that a cluster installs only if it wants them.

#### Scenario: Another image
- **WHEN** 2k8s-hub's identity creates a Job there with another image, command, volume or environment
- **THEN** the apiserver refuses it

#### Scenario: No template
- **WHEN** the template does not exist
- **THEN** the apiserver refuses each Job of 2k8s-hub in that namespace
