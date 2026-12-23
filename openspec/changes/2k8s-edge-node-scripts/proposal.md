# Proposal

Part of the stages S8 and S9 of `openspec/reference/2k8s-edge/README.md` (R12, R13, R15; decisions D10, D11, D12).
**Decided 2026-12-23, not built.** The code on `main` still has the CRD `EdgeNodeUpgrade`.
[v] checked, with how; [i] inferred; [?] open.

## Why

`2k8s-hub` walks upgrades and conversions itself, from an `EdgeNodeUpgrade`: groups, order, concurrency, drains, failures, stops,
the report. Whoever has many edge nodes has a rolling upgrade already, for the core and for what is on the hosts, and it does all
this too. Then there are two of them, one waiting for the other.

The work on the node is not in the hub. The node agent downloads the versions, checks them, switches and goes back by itself; the hub
only writes the target into the Node's annotation `edge.2you.io/target-version` [v: `internal/controller/upgrade`, `internal/agent`].
And for the rest the hub needs rights that a taken-over hub would have too: to evict pods, to run privileged Jobs,
and with KubeEdge to delete and create Nodes.

Nothing has been released with the CRD, so it can go without a way over. Later it could not.

## What Changes

- **2k8s-edge orchestrates nothing.** The CRD `EdgeNodeUpgrade` goes, with its controllers and the hub's rights for them. The order
  of the nodes, what runs in parallel, when to stop and the report belong to the caller: a person, a pipeline or an installer.
- **A script upgrades one node**, with kubectl and the caller's rights, without ssh: it cordons and drains if asked to, sets the target,
  waits until the node reports it and is Ready, and uncordons what it cordoned. Its exit code tells done, failed and not reachable apart.
- **The owner's host step** becomes an option of that script: a pod from the caller's manifest, run on the node before the target is set.
  So is taking the applications off, which containerd needs.
- **A script converts one host** from KubeEdge, or back, run on that host by whoever can get there. It is today's `convert.sh` without the Job,
  the pod and the image around it: it checks, downloads and tries the hub while edgecore still runs, and switches in a systemd
  unit that goes back by itself. The caller drains the node.
- **A small script for the Node of a conversion**, with kubectl: labels and taints of either side, and a new Node where it needs another podCIDR.
- **The image `2k8s-edge-convert`**, the ConfigMap `convert-settings`, and the RBAC and admission policies for these Jobs go.

What stays: the node agent with its checks and its way back; the ConfigMaps `edge-artifacts` and `kubelet-config`; the CRD `Site`; NodeGroups and
sites kept in step for clusters with nodes of both kinds [?: proposed that the hub does it, see `design.md`].

### What is lost

- An upgrade ends with the machine that runs it. A node in the middle finishes or goes back by itself, but nobody starts the next one or uncordons it until
  the script runs again.
- No groups, concurrency and pending nodes in 2k8s-edge itself: with many nodes and no pipeline, a loop has to do.
- Not everything is done through objects in the cluster any more: R13 and D12 now say what is.

## Capabilities

### New Capabilities

- `2k8s-edge/node-scripts`: what the scripts do to one node, and what they leave to the caller.

### Modified Capabilities

None yet: `node-lifecycle`, `host-step` and `kubeedge-upgrade` are not main specs. Their requirements about `EdgeNodeUpgrade` are replaced by those
here, and are taken out of their changes together with the code (`tasks.md`, 1.4).

## Impact

- `api/edge/v1alpha1`, `deploy/crds`: `EdgeNodeUpgrade` and its client. `internal/controller/{upgrade,convert,hoststep,nodejob}`, but for what others use.
- `deploy/hub/rbac.yaml`, `deploy/hub/policy.yaml`: fewer rights, and no policies for Jobs. `deploy/kubeedge`, `deploy/host-step`.
- `Dockerfile.convert`, the release workflow, the release's manifests for KubeEdge and host steps.
- `docs/releases.md`, `docs/install.md`, `deploy/node/README.md`, `deploy/kubeedge/README.md`: what an operator does.
- The change `2k8s-edge-host-software`: containerd and runc are named to the script, not in an object.
