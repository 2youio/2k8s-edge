# Tasks

## 1. The way there

- [x] 1.1 An outline of the scripts: names, options, exit codes, output, what is left at each point where they can be stopped
- [x] 1.2 `deploy/scripts/upgrade-node.sh`, with the drain, the host step and the pods of DaemonSets as options; offline nodes
- [x] 1.3 `deploy/kubeedge/convert.sh` for one host; `node.sh` for its Node, with a new podCIDR
- [x] 1.4 `EdgeNodeUpgrade`, its controllers, the hub's rights and policies for them and the image `2k8s-edge-convert` are gone
- [x] 1.5 `2k8s-hub` keeps NodeGroups and sites in step; nobody counts the nodes of KubeEdge

## 2. Tests

- [x] 2.1 The scripts with a real kubectl against a stand-in for the apiserver, and with one for systemd: every exit code, and a stop at each step
- [ ] 2.2 `tests/cluster/upgrade.sh` and `kubeedge.sh` with the scripts. Written; CI has not run them

## 3. Documents

- [x] 3.1 `docs/releases.md`, `docs/install.md`, the READMEs of `deploy/node`, `deploy/kubeedge` and `deploy/host-step`, with a loop over nodes for who has no pipeline
