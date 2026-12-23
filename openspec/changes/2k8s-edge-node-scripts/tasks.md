# Tasks

## 1. The way there

- [x] 1.1 An outline of the scripts: names, options, exit codes, output, what is left at each point where they can be stopped
- [ ] 1.2 The script for one node, with the drain, the host step and taking the applications off as options; offline nodes
- [ ] 1.3 The script for one host, from `deploy/kubeedge/convert.sh`; the script for its Node, with a new podCIDR
- [ ] 1.4 Take out `EdgeNodeUpgrade`, its controllers, the hub's rights and policies for them and the image `2k8s-edge-convert`; and the requirements for them from
  the changes `2k8s-edge-lifecycle`, `2k8s-edge-host-step`, `2k8s-edge-host-software` and `2k8s-edge-upgrade`
- [ ] 1.5 Get a decision on the proposal in `design.md` for who keeps NodeGroups and sites in step, and who counts the nodes of KubeEdge

## 2. Tests

- [ ] 2.1 The scripts against a stand-in for kubectl and systemd: every exit code, and a stop at each step
- [ ] 2.2 `tests/cluster/upgrade.sh` and `kubeedge.sh` with the scripts, with the cases that they have now

## 3. Documents

- [ ] 3.1 `docs/releases.md`, `docs/install.md`, the READMEs of `deploy/node`, `deploy/kubeedge` and `deploy/host-step`, with a loop over nodes for who has no pipeline
