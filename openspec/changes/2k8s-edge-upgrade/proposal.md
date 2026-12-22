# Proposal

Stage S9 of `openspec/reference/2k8s-edge/README.md` (R12; decisions D11, D12). Needs S3, S5,
S6, S7, S8.

## Why

2k8s-edge does not have to be compatible with KubeEdge. Every existing cluster (dev, build,
vs-pre, vs-prod) still has to get from KubeEdge to 2k8s-edge, with no new cluster and no loss of
workloads. Edge sites are converted when their owners agree to it, a node at a time. So a
cluster has to run both kinds of node for as long as it takes: days or weeks, across further
cluster upgrades.

## What Changes

- **A cluster upgrade to a 2k8s-edge build adds 2k8s-edge beside KubeEdge.** It installs
  2k8s-hub, the egress selector and the CRDs, and converts no node. cloudcore, iptables-manager
  and the NLB ports 10000-10004 stay in place.
- **Nodes convert one by one, through the API (D12).** An operator, or the provisioning API,
  creates an `EdgeNodeUpgrade` in conversion mode that names the nodes. That can be one node, a
  list, or a selector with groups and a concurrency as in S8. For each node, 2k8s-hub:
  - drains the node;
  - runs a Job pinned to it. The Job installs kubelet and `2k8s-kube-api` as host services, saves
    edgecore's files and stops edgecore. It runs privileged and starts the switch as a transient
    systemd unit, so the switch outlives edgecore's pods. It gets a 1-hour bootstrap token from a
    Secret;
  - waits for the kubelet to re-register under the same Node name, labels and taints, and for
    Ready and `EdgeSoftwareCurrent`;
  - uncordons the node.

  No ssh. A node that is not Ready under KubeEdge stays pending in its `EdgeNodeUpgrade` until it
  is back.
- **Revert per node** while cloudcore is up: the conversion mode's reverse restores edgecore from
  the saved files, under the same Node name.
- **Coexistence for as long as needed (D11).** While any KubeEdge node is in the cluster, the
  following hold:
  - **Edge DaemonSets** keep one pod template for both kinds of node, reading `127.0.0.1:10550`.
    KubeEdge-only DaemonSets (meta-v2-ghost-check) select
    `capability.2you.io/edge-agent notin (2k8s-edge)`.
  - **Sites are kept in step both ways.** cloudcore filters endpoints for KubeEdge nodes by
    NodeGroup; `2k8s-kube-api` filters for 2k8s-edge nodes by zone. A controller in 2k8s-hub keeps
    every node of a site in its site's NodeGroup, whatever its agent, and every NodeGroup member's
    site and zone labels set. Both kinds of node in a site then see the same endpoints.
  - **exec, logs and metrics** reach both kinds of node: 2k8s-hub's direct dial passes KubeEdge
    targets to the existing DNAT (S3).
  - **KubeEdge nodes keep today's node upgrade**, and new nodes join as 2k8s-edge.
  - **Every build** keeps cloudcore and the KubeEdge pieces of the installer for as long as any
    cluster still has a KubeEdge node.
- **KubeEdge is removed when no KubeEdge node is left.** The first install or upgrade after that
  removes cloudcore, iptables-manager, NodeGroups and the KubeEdge CRDs, meta-v2-ghost-check and
  its alerts, NLB ports 10000-10004 and their prefix-list rules. The edge DaemonSets then go back to
  the default token volume in place of `kube-api-access-48h` (D7). Removing the fork's build job and
  keadm from the build is a rollout-cleanups task, gated on no KubeEdge node on any cluster.
- **The acceptance suite is ported.** INV-1…INV-12 and the disruptions are renamed from cloudcore
  to 2k8s-hub, and a long partition scenario comes from S7. A mixed-cluster scenario runs the invariants
  against a site with nodes of both kinds, before and after a conversion and a revert.
- **Specs that describe KubeEdge** are rewritten or removed when KubeEdge goes:
  `edge-node/offline-tokens`, `edge-node/ghost-row-alerts`, `edge-node/failed-cloud-requests`, the
  `site-local/*` NodeGroup parts, and `kubeedge-acceptance/*`.

## Capabilities

### New Capabilities

- `2k8s-edge/kubeedge-upgrade`: how a KubeEdge cluster runs both kinds of node, converts them one
  at a time, and drops KubeEdge at the end.

### Modified Capabilities

- The specs named in the last bullet. Their deltas will be written when this stage starts,
  against the specs as they are then.

## Impact

- `cmd/2k8s-hub`: the conversion mode, the NodeGroup and site sync controller, and the
  conversion Job's image (POSIX `sh` scripts).
- Core installer: install 2k8s-hub beside cloudcore; remove KubeEdge only after the last
  KubeEdge node.
- Provisioning API and console: convert or revert named nodes by creating an `EdgeNodeUpgrade`,
  and show each node's agent [?: as a node attribute, or read from the Node label].
- `openspec/changes/rollout-cleanups/tasks.md`: the KubeEdge removal tasks and their gates.
- `ke/tests/acceptance`: the port and the mixed-site scenario.
- Runbooks: converting a site; a node that stays offline.
