# Tasks

## 1. Checks first

- [x] 1.2 The kubelet takes over a Node of KubeEdge's with its labels (CI, kubeedge)
- [x] 1.3 On a cluster: cloudcore shows a KubeEdge node the endpoints on a converted member of its NodeGroup (kubeedge). v1.23.1 filters `Endpoints`, and `EndpointSlice`s only once a node has asked it for a custom resource

## 2. Coexistence

- [x] 2.1 2k8s-hub and cloudcore in one cluster; no node touched until its conversion (CI, kubeedge, where 2k8s-edge is installed first)
- [x] 2.2 NodeGroup ↔ site and zone sync controller in 2k8s-hub; `Site` objects
- [x] 2.3 What DaemonSets need to run on nodes of both kinds or of one (`deploy/kubeedge/README.md`)

## 3. Conversion

- [x] 3.2 The switch on the host: a systemd unit, its way back after a failure, a timeout or a reboot (`deploy/kubeedge/convert.sh`)
- [x] 3.4 A new Node with a new podCIDR, where that of the old one does not fit
- [x] 3.5 The cgroup driver of containerd as the kubelet's, and back

## 4. On a cluster

- [x] 4.1 With the scripts, in CI (kind 1.32, KubeEdge v1.23.1), one node: a conversion that fails with edgecore untouched, a conversion, a revert, another conversion; labels, site and DaemonSets after each, `exec` and `logs` after the conversions.
- [x] 4.2 A site with nodes of both kinds: both see the same endpoints before and after a conversion and a revert (kubeedge)
- [x] 4.3 A reboot of the host in the middle of a switch, in both directions (kubeedge; `TestPowerCuts` cuts the script at each step)
- [x] 4.4 The CI job is a required one
