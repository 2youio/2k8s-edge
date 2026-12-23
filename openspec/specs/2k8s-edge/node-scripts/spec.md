# 2k8s-edge/node-scripts Specification

## Purpose

How one edge node gets other versions, or changes between KubeEdge and 2k8s-edge, and what is left to whoever runs the scripts.

## Requirements

### Requirement: 2k8s-edge does not walk over nodes
2k8s-edge SHALL have no object and no controller that upgrades or converts several nodes. `2k8s-hub` SHALL have no right to evict pods, to create
Jobs, or to delete or create Nodes.

#### Scenario: A taken-over hub
- **WHEN** someone uses the credentials of `2k8s-hub`
- **THEN** they cannot run a pod on a node, and cannot delete or replace a Node

### Requirement: A script upgrades one node without ssh
A script SHALL give one 2k8s-edge node the target versions with kubectl, wait until the node reports them and is Ready, and say so. It SHALL cordon
and drain the node only if asked to, uncordon only what it has cordoned, and take versions only of a build in ConfigMap `2k8s-edge/edge-artifacts`.

#### Scenario: Success
- **WHEN** the script runs for `edge-0001` with a build that the cluster has the sums of
- **THEN** the node runs its versions, has the label `2you.io/version` with the build, and the exit code says done

#### Scenario: The new version does not start
- **WHEN** the node agent goes back to the versions of before
- **THEN** the exit code says failed, `reason=` has the agent's reason, and the target is that of before, also if another run has taken over

#### Scenario: An operator's cordon
- **WHEN** the node was cordoned before the script ran
- **THEN** it stays cordoned

#### Scenario: Offline
- **WHEN** the node has no tunnel
- **THEN** the script says that it is not reachable, or, if asked to, sets the target without waiting, and the node applies it when it is back

#### Scenario: A pod without a controller
- **WHEN** the script is to drain a node that runs a pod no controller owns
- **THEN** no pod is evicted, the exit code says failed, `reason=` names the pod, and the node is uncordoned

#### Scenario: Kubelet down
- **WHEN** a node has a tunnel but is not Ready, and the script is asked to repair it
- **THEN** the node gets the versions without a drain

### Requirement: Work that restarts containers can take all pods off
If asked to, the script SHALL after the drain also take the pods of DaemonSets off, with a `NoExecute` taint whose key the caller names; those that
tolerate it stay. After the work it SHALL take the taint off, and SHALL wait until the DaemonSets that were Ready there are so again.

#### Scenario: DaemonSet does not come back
- **WHEN** a DaemonSet that was Ready on the node is not Ready again in time
- **THEN** the exit code says not ended, `reason=` names it, and the node has no taint and no cordon of the script

### Requirement: A caller can add a step of its own on the host
If asked for a revision, the script SHALL run the pod of a PodTemplate of that revision on the node, before it sets the target, and SHALL not set the target if
the pod fails. A node on which that revision has succeeded SHALL not get it again, and no node SHALL be able to say so itself.

#### Scenario: Only the host parts change
- **WHEN** the node has the versions and not the revision
- **THEN** the pod runs, and the kubelet is not restarted

#### Scenario: Another revision
- **WHEN** the PodTemplate has another revision than the one asked for
- **THEN** nothing is changed, and the exit code says refused

#### Scenario: A failed step
- **WHEN** the pod ends with an error
- **THEN** the exit code says failed, `reason=` has its last message, and the node keeps its versions

### Requirement: A script converts one host and goes back by itself
A script run on a KubeEdge host SHALL switch it to 2k8s-edge, and another call SHALL switch it back while cloudcore is up. It SHALL download and check
everything and try the hub before edgecore stops. If the node does not come up in time, or the host restarts half way, the host SHALL run edgecore again.

#### Scenario: A wrong sum
- **WHEN** a downloaded binary does not have its sum
- **THEN** edgecore has not been stopped, and the exit code says refused

#### Scenario: The connection of the caller breaks
- **WHEN** the shell that runs the script ends during the switch
- **THEN** the switch ends or goes back all the same, and the next call says which

#### Scenario: Another cgroup driver
- **WHEN** the containerd of the host has the cgroup driver `cgroupfs`, and the kubelet's config has `systemd`
- **THEN** the switch gives containerd the kubelet's, and the way back the old one

### Requirement: A script gives a converted node its Node
A script SHALL set on a Node what the side of its host needs, take it off again on the way back, and, if asked to, put a Node without a podCIDR in the
place of the old one. It SHALL keep the old Node in a ConfigMap from before it is deleted until the new one is there.

#### Scenario: The Node is told late
- **WHEN** the kubelet of the new side has already written its version when the script is called, on the way there or back
- **THEN** the script does the same as before that, and the host has waited for it

#### Scenario: Killed between the two
- **WHEN** the script is killed after it has deleted the Node, and run again on another machine
- **THEN** the Node is there again with its labels, annotations and taints

### Requirement: A script can be interrupted and run again
Each script SHALL reach the same end when it is run again after it was stopped at any point.

#### Scenario: Killed after the drain
- **WHEN** the upgrade script is killed when the node is drained, and run again
- **THEN** the node is upgraded and uncordoned
