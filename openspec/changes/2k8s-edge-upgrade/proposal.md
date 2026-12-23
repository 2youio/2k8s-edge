# Proposal

> **Changed 2026-12-23:** a script on the host converts a node, called by whoever drains it; no `EdgeNodeUpgrade`, no Job and no image. How both kinds of node live side by side stays. [`2k8s-edge-node-scripts`](../2k8s-edge-node-scripts/proposal.md) replaces it. What
> follows describes the code as it is until then.

Stage S9 of `openspec/reference/2k8s-edge/README.md` (R12; decisions D11, D12). Needs S3, S5,
S6, S7, S8.

## Why

2k8s-edge does not have to be compatible with KubeEdge. A cluster with KubeEdge still has to get to 2k8s-edge, with
no new cluster and no loss of workloads. Edge sites are converted when their owners agree to it, a node at a time.
So a cluster has to run both kinds of node for as long as it takes: days or weeks, across cluster upgrades.

## What Changes

- **2k8s-edge is installed beside KubeEdge.** 2k8s-hub, the CRDs and `2k8s-edge-kubeedge.yaml`, which has the rights for
  conversions, convert no node and change nothing of KubeEdge's. Without that manifest, or without KubeEdge's CRDs, none of this runs.
- **Nodes convert one by one, through the API (D12).** An `EdgeNodeUpgrade` with `mode: Convert` names nodes, or has groups
  with selectors and a concurrency as in S8. For each node, 2k8s-hub:
  - cordons and drains it, and takes the pods of DaemonSets off with the maintenance taint;
  - makes a new Node under the same name if its podCIDR is not one that 2k8s-hub would give: with the old labels,
    annotations and taints and a new podCIDR, once `cloudcore` has forgotten the old one. Only where `renew-pod-cidrs`
    allows it, as kube-controller-manager must not give podCIDRs then;
  - runs a privileged Job pinned to it. While edgecore still runs, the Job downloads the binaries, checks their sums and tries the
    hub, with a bootstrap token that expires with `nodeTimeout`. Then a systemd unit on the host does the switch, as the end of
    edgecore ends the Job's pod: it saves edgecore's files, gives containerd the kubelet's cgroup driver if it has another, and
    starts the kubelet and `2k8s-kube-api`;
  - waits until the node is Ready, takes the taint off, waits for the DaemonSets and the settle time, and uncordons it.

  No ssh. A node that is not Ready, or whose zone is not yet that of its site, stays pending until it is.
- **A switch that fails goes back**: after a failure, a timeout or a reboot half way the host runs edgecore again.
- **Revert per node** while cloudcore is up: `mode: Revert` restores edgecore from the saved files. The node keeps a new podCIDR.
- **Coexistence for as long as needed (D11):**
  - **DaemonSets** can run on nodes of both kinds from one pod template, as `2k8s-kube-api` listens at
    `127.0.0.1:10550`. Those for one kind select it by `capability.2you.io/edge-agent`.
  - **Sites are kept in step both ways.** cloudcore filters endpoints for KubeEdge nodes by NodeGroup, `2k8s-kube-api` for
    2k8s-edge nodes by zone. A controller in 2k8s-hub keeps every node of a site in the NodeGroup of the same name, whatever its
    agent, and the site and zone labels of every member set. If both changed, the site's label wins.
  - **exec, logs and metrics** of KubeEdge nodes stay on their own way: the shared port of S3 is not theirs.
  - **An ordinary `EdgeNodeUpgrade`** leaves KubeEdge nodes alone.
- **When KubeEdge can go**: ConfigMap `2k8s-edge/kubeedge-nodes` counts the nodes that run edgecore or may go back to it.
  Removing KubeEdge is up to the cluster's owner; 2k8s-edge does not do it.

## Capabilities

### New Capabilities

- `2k8s-edge/kubeedge-upgrade`: how a KubeEdge cluster runs both kinds of node, converts them one
  at a time, and learns when KubeEdge is no longer needed.

### Modified Capabilities

None.

## Impact

- `internal/controller/{upgrade,convert,nodegroup}`: the modes, the Jobs, the NodeGroup and site sync, the count.
- `deploy/kubeedge`: RBAC, admission policies, the script, a page for operators. `Dockerfile.convert`: the Job's image.
- `cmd/2k8s-kube-api`: the command `fetch`; `deploy/node/join.sh`: `stop`, `reset --keep-pods`.
