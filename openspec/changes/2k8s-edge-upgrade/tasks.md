# Tasks

## 1. Checks first

- [ ] 1.1 On a dev KubeEdge node: a privileged Job (hostPID, transient systemd unit) can stop edgecore and start kubelet, and its work survives edgecore stopping
- [ ] 1.2 kubelet re-registering under a KubeEdge Node's name keeps labels and taints; list the KubeEdge-only fields left on the Node

## 2. Core

- [ ] 2.1 NodeGroup → site and zone labels, `Site` objects
- [ ] 2.2 Conversion mode of the `EdgeNodeUpgrade` controller; the conversion Job and image; revert mode
- [ ] 2.3 KubeEdge-only DaemonSets select `edge-agent notin (2k8s-edge)`
- [ ] 2.4 KubeEdge removal behind the gate; the rollout-cleanups task

## 3. Acceptance suite

- [ ] 3.1 Port invariants and disruptions to 2k8s-hub; the 24-hour scenario (S7); a mixed-cluster scenario

## 4. Specs

- [ ] 4.1 Deltas for `edge-node/*`, `site-local/*`, `kubeedge-acceptance/*` as listed in the proposal

## 5. Rollout

- [ ] 5.1 dev, then build: upgrade, convert, one revert, one node kept offline through the upgrade
- [ ] 5.2 vs-pre, vs-prod on their next release
