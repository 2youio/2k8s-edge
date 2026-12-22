# Tasks

## 1. Checks first

- [x] 1.1 A privileged Job on a KubeEdge node can have edgecore stopped and the kubelet started, and the work survives the end of its pod (CI, kubeedge)
- [x] 1.2 The kubelet takes over a Node of KubeEdge's with its labels (CI, kubeedge)
- [ ] 1.3 On a cluster: cloudcore shows a KubeEdge node the endpoints on a converted member of its NodeGroup

## 2. Coexistence

- [x] 2.1 2k8s-hub and cloudcore in one cluster; no node touched until an upgrade names it (CI, kubeedge, where 2k8s-edge is installed first)
- [x] 2.2 NodeGroup ↔ site and zone sync controller in 2k8s-hub; `Site` objects
- [x] 2.3 What DaemonSets need to run on nodes of both kinds or of one (`deploy/kubeedge/README.md`)

## 3. Conversion

- [x] 3.1 Modes `Convert` and `Revert` of `EdgeNodeUpgrade` (names, selectors, concurrency); the Job and its image
- [x] 3.2 The switch on the host: a systemd unit, its way back after a failure, a timeout or a reboot (`deploy/kubeedge/convert.sh`)
- [x] 3.3 The pods of DaemonSets off the node for the time of the switch, and back
- [x] 3.4 A new Node with a new podCIDR, where that of the old one does not fit
- [x] 3.5 The cgroup driver of containerd as the kubelet's, and back
- [x] 3.6 Admission policies that bound what the hub may do for it (`deploy/kubeedge/policy.yaml`)

## 4. The end of KubeEdge

- [x] 4.1 ConfigMap `2k8s-edge/kubeedge-nodes`: how many nodes need KubeEdge, since when none does

## 5. On a cluster

- [x] 5.1 CI (kind 1.32, KubeEdge v1.23.1), one node: a conversion that fails with edgecore untouched, a conversion, a revert, another conversion; labels, site and DaemonSets after each, `exec` and `logs` after the conversions. The job may still fail without failing the run
- [ ] 5.2 A site with nodes of both kinds: both see the same endpoints before and after a conversion and a revert
- [ ] 5.3 A reboot of the host in the middle of a switch (`TestPowerCuts` cuts the script at each step)
- [ ] 5.4 The CI job becomes a required one
