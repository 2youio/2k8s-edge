# Tasks

Part 2 goes on after 2.1 only when its result has been looked at.

## 1. The files of a release

- [x] 1.1 `deploy/node` embedded into `2k8s-kube-api`; written, checked and rolled back by the agent; `/opt/2k8s-edge/share`
- [x] 1.2 The versions are reported only after the files; a drop-in with its own `ExecStart=` is named in the condition
- [x] 1.3 Test: a new `2k8s-kube-api` starts with the last release's units; an agent that ends at each of its writes
- [x] 1.4 Cluster test: a release with another unit, and one whose unit does not work (CI, upgrade)

## 2. containerd and runc

- [x] 2.1 First, by hand in a throwaway cluster of CI: 1.7 to 2.3 and back, with pods that stayed. Back works; it restarts the pods started since
- [x] 2.2 `join.sh reset` and `convert.sh revert` give the host its own containerd back
- [x] 2.3 Nodes download from the releases of containerd and runc, or all from a mirror; `hack/runtime.sh` checks who made the files and prints the sums
- [x] 2.4 The agent: refusals, switch, sandbox as the health check, rollback
- [x] 2.5 `--containerd` and `--runc` of `upgrade-node.sh`, only with `--drain` and `--evict-daemonsets`; nodes with an older agent are refused
- [x] 2.6 Cluster test: a good version, one that does not start, a `runc` that does not work, a reboot half way, a revert to KubeEdge; from 1.7 and from 2.2. (CI, containerd and kubeedge)
- [x] 2.7 On a real host: the node agent replaces containerd and goes back
  - a real host of Ubuntu 22.04 with Calico, 26.12.0-rc1 and `upgrade-node.sh`: from its own 2.2.1 to 2.3.8 and back; the pods that were not taken off ran on both times
  - throwaway hosts of Ubuntu 22.04 (2.2.1) and 26.04 (2.2.2), the distribution's package without a config file, with and without Calico: to 2.3.8 and back, no container changes; power cuts
    at 8 points of each way, from the download to after the switch; a reboot by `systemctl` during it
  - real hosts of both, with Calico and the host's own containerd: a conversion, a revert, another conversion, an upgrade
- [x] 2.8 No copies of `runc` are published, so the source of what is in it is upstream's matter
- [x] 2.9 A conversion whose kubelet needs a newer containerd than the host has: refused before `edgecore` stops

## 3. Settings and CAs

- [x] 3.1 ConfigMap `node-settings` in the manifest, the nodes' Role; tried first, applied, rolled back, reported
- [x] 3.2 CAs with an overlap; docs with the order of a change, and what becomes of offline nodes
- [x] 3.3 Cluster test: another hub address, one that does not work. A new hub CA has only a Go test (CI, upgrade)
