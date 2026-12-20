# Proposal

Stage S9 of `openspec/reference/2k8s-edge/README.md` (R12; decisions D11, D12). Needs S3, S5,
S6, S7, S8.

## Why

2k8s-edge does not have to be compatible with KubeEdge, but every existing cluster (dev, build,
vs-pre, vs-prod) has to get from KubeEdge to 2k8s-edge by an upgrade. The upgrade must not lose
the edges' workloads, and must not need a new cluster.

## What Changes

- **A cluster upgrade to the first 2k8s-edge build converts the cluster.** The core install adds
  2k8s-hub, the egress selector and the CRDs, and keeps cloudcore running.
- **Sites before nodes.** NodeGroup membership (`apps.kubeedge.io/belonging-to`) becomes
  `topology.2you.io/site` and the zone label, and a `Site` object is made for each group, before
  any node converts. A node with no group gets no site, which is today's behaviour.
- **Nodes convert in place, through the API (D12).** The `EdgeNodeUpgrade` controller (S8)
  gets a conversion mode. For each KubeEdge node, with the same groups, concurrency and drain:
  - drain the node;
  - run a Job pinned to it that installs containerd's config, kubelet and `2k8s-kube-api` as host
    services and stops edgecore. The Job runs privileged and starts the switch as a transient
    systemd unit, so the switch outlives edgecore's pods. It gets a 1-hour bootstrap token from a
    Secret;
  - the kubelet re-registers under the same Node name, labels and taints;
  - wait for Ready and `EdgeSoftwareCurrent`, then uncordon.

  No ssh. When the Job cannot run (the node is NotReady under KubeEdge), the node stays pending.
- **Rollback per node** while cloudcore is up: the Job's reverse mode restores edgecore from the
  files it saved.
- **Mixed while converting (D11):** the edge DaemonSets keep one pod template, reading
  `127.0.0.1:10550`. KubeEdge-only DaemonSets (meta-v2-ghost-check) select
  `capability.2you.io/edge-agent notin (2k8s-edge)`. exec and logs reach both kinds of node (S3).
- **KubeEdge is removed when no KubeEdge node is left.** That means cloudcore, iptables-manager,
  NodeGroups and the KubeEdge CRDs, meta-v2-ghost-check and its alerts, NLB ports 10000-10004 and
  their prefix-list rules, the fork's build job and keadm in the build. This is a rollout-cleanups
  task with the gate "no node with `capability.2you.io/edge-agent` other than `2k8s-edge` on any
  cluster".
- **The acceptance suite is ported.** INV-1…INV-12 and the disruptions are renamed from cloudcore
  to 2k8s-hub, a 24-hour scenario comes from S7, and a mixed-cluster scenario is run during the
  conversion.
- **Specs that describe KubeEdge** are rewritten or removed: `edge-node/offline-tokens`,
  `edge-node/ghost-row-alerts`, `edge-node/failed-cloud-requests`, the `site-local/*` NodeGroup
  parts and `kubeedge-acceptance/*`.

## Capabilities

### New Capabilities

- `2k8s-edge/kubeedge-upgrade`: how a KubeEdge cluster becomes a 2k8s-edge cluster.

### Modified Capabilities

- The specs named in the last bullet. Their deltas will be written when this stage starts,
  against the specs as they are then.

## Impact

- `ke/2k8s-edge/hub`: the conversion mode and the conversion Job's image (POSIX `sh` scripts).
- Core installer: NodeGroup→site migration, keeping cloudcore until the gate, then removing it.
- `openspec/changes/rollout-cleanups/tasks.md`: the KubeEdge removal task and its gate.
- `ke/tests/acceptance`: the port, the mixed scenario.
- Runbooks: a node that stays offline through the upgrade.
