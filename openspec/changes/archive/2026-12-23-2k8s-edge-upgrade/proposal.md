# Proposal

> **Changed 2026-12-23:** the conversion by an `EdgeNodeUpgrade` and a Job was built and is gone again: scripts convert one node
> ([`2k8s-edge-node-scripts`](../archive/2026-12-23-2k8s-edge-node-scripts/proposal.md)). What is left here is how both kinds of node live side by side.

Stage S9 of `openspec/reference/2k8s-edge/README.md` (R12; decisions D11, D12). Needs S3, S5,
S6, S7, S8.

## Why

2k8s-edge does not have to be compatible with KubeEdge. A cluster with KubeEdge still has to get to 2k8s-edge, with
no new cluster and no loss of workloads. Edge sites are converted when their owners agree to it, a node at a time.
So a cluster has to run both kinds of node for as long as it takes: days or weeks, across cluster upgrades.

## What Changes

- **2k8s-edge is installed beside KubeEdge.** 2k8s-hub, the CRD and `2k8s-edge-kubeedge.yaml`, which has the rights for
  NodeGroups, convert no node and change nothing of KubeEdge's. Without that manifest, or without KubeEdge's CRDs, none of this runs.
- **Coexistence for as long as needed (D11):**
  - **DaemonSets** can run on nodes of both kinds from one pod template, as `2k8s-kube-api` listens at
    `127.0.0.1:10550`. Those for one kind select it by `capability.2you.io/edge-agent`.
  - **Sites are kept in step both ways.** cloudcore filters endpoints for KubeEdge nodes by NodeGroup, `2k8s-kube-api` for
    2k8s-edge nodes by zone. A controller in 2k8s-hub keeps every node of a site in the NodeGroup of the same name, whatever its
    agent, and the site and zone labels of every member set. If both changed, the site's label wins.
  - **exec, logs and metrics** of KubeEdge nodes stay on their own way: the shared port of S3 is not theirs.
- **When KubeEdge can go** is up to the cluster's owner; 2k8s-edge does not remove it.

## Capabilities

### New Capabilities

- `2k8s-edge/kubeedge-upgrade`: how a KubeEdge cluster runs both kinds of node.

### Modified Capabilities

None.

## Impact

- `internal/controller/nodegroup`: the NodeGroup and site sync.
- `deploy/kubeedge`: RBAC, and a page for operators.
