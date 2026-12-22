# Tasks

## 1. Checks first

- [ ] 1.1 On a dev KubeEdge node: a privileged Job (hostPID, transient systemd unit) can stop edgecore and start kubelet, and its work survives edgecore stopping
- [ ] 1.2 kubelet re-registering under a KubeEdge Node's name keeps labels and taints; list the KubeEdge-only fields left on the Node
- [ ] 1.3 cloudcore's `range-nodegroup` filter includes endpoints on a non-KubeEdge NodeGroup member, so a KubeEdge node sees a converted neighbour's endpoints

## 2. Coexistence

- [ ] 2.1 Core install on a KubeEdge cluster: 2k8s-hub, egress selector, CRDs beside cloudcore; no node touched
- [ ] 2.2 NodeGroup ↔ site and zone sync controller in 2k8s-hub; `Site` objects
- [ ] 2.3 KubeEdge-only DaemonSets select `edge-agent notin (2k8s-edge)`; edge DaemonSets keep one template
- [ ] 2.4 New nodes join as 2k8s-edge on a mixed cluster; KubeEdge nodes keep today's node upgrade

## 3. Conversion

- [ ] 3.1 Conversion and revert modes of `EdgeNodeUpgrade` (names, selector, concurrency); the conversion Job and image
- [ ] 3.2 Provisioning API and console: convert or revert named nodes, show each node's agent

## 4. Removal

- [ ] 4.1 Remove KubeEdge on the first install or upgrade with no KubeEdge node; rollout-cleanups tasks for the build job and keadm, gated on no KubeEdge node on any cluster
- [ ] 4.2 With no KubeEdge node left, the edge DaemonSets drop `kube-api-access-48h` for the default token volume; not before, as both kinds of node share the pod template

## 5. Acceptance suite and specs

- [ ] 5.1 Port invariants and disruptions to 2k8s-hub; the long partition scenario (S7); the mixed-site scenario around a conversion and a revert
- [ ] 5.2 Deltas for `edge-node/*`, `site-local/*`, `kubeedge-acceptance/*` as listed in the proposal

## 6. Rollout

- [ ] 6.1 dev, then build: upgrade, convert one node, a site of mixed nodes for a week, one revert, one node kept offline
- [ ] 6.2 vs-pre, vs-prod: upgrade with their next release; convert nodes as their owners agree
