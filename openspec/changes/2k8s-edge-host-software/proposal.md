# Proposal

> **Changed 2026-12-23:** `EdgeNodeUpgrade` is given up for a script that upgrades one node
> ([`2k8s-edge-node-scripts`](../2k8s-edge-node-scripts/proposal.md)). Read "an upgrade names containerd" as an option of that script.

Part of stage S8 of `openspec/reference/2k8s-edge/README.md` (R13, R15, R16; decisions D12, D15). Approved by the user on 22 December 2026; part 1 is built first.
[v] checked, with how; [i] inferred; [?] open.

## Why

An `EdgeNodeUpgrade` replaces the kubelet and `2k8s-kube-api`. The rest of what a join puts on a host stays as it was on that
day, unless someone runs the join again over ssh:

- **The release's own files**: the systemd units, `join.sh`, `node.env`, three CA files. So a release cannot give
  `2k8s-kube-api` another flag, and a cluster cannot give its edges another address of the hub or another CA.
- **containerd and runc**: they get no security fixes, and will hold the kubelet back. containerd 1.7 is out of support since
  30 September 2026 [v, its RELEASES.md]. From 1.38 on the kubelet no longer has its fallback for runtimes without the call
  `RuntimeConfig`, which 1.7 lacks [v, the changelogs of 1.36 and 1.37, and the source of 1.7.36].

## What Changes

Three parts, each useful without the others, in this order:

1. **The release's files come with `2k8s-kube-api`.** They are built into its binary. So the sum that a node checks today covers
   them, there is nothing more to download, and the previous binary has the previous files. After an upgrade the
   new `2k8s-kube-api` puts them in place, and goes back to the previous release if it does not get through to the
   apiserver with them.
2. **The cluster's settings of a node come from the cluster**: a ConfigMap `2k8s-edge/node-settings` for the hub's address, the pod
   signer and the download mirror, and the CAs from where the cluster publishes them. The node agent applies them as it applies
   the kubelet's config today: it tries them first, and takes them back if they fail.
3. **containerd and runc, only if an upgrade names them**: `spec.versions.containerd` and `spec.versions.runc`. The node agent puts
   them beside those of the host, points containerd's unit at them, and goes back if no pod can start. Nodes of
   upgrades that do not name them keep the host's.

```yaml
spec:
  build: "2027.03"
  versions: {kubelet: v1.37.2, kubeApi: 27.3.0, containerd: 2.3.8, runc: 1.5.3}   # the last two are optional
  evictApplications: true   # required with containerd or runc
```

## Decisions of the user

| | Question | Decided | Otherwise |
|---|---|---|---|
| 1 | Build all three parts? | 1 first, then 3, then 2 | 1 alone already ends the need to join again for a new unit |
| 2 | Do settings and CAs reach all nodes at once, or in the order of an upgrade? | at once, as the kubelet's config does today; each node tries them first and goes back by itself | in order: slower and safer, but needs a revision in `EdgeNodeUpgrade` |
| 3 | Who publishes the containerd and runc that nodes download? | this repository's releases, unchanged from upstream and with the signatures checked, as for the kubelet | nodes load from upstream: no work with licenses, but other paths, also in each mirror |
| 4 | Hosts whose containerd others use too, such as Docker | refused, with the reason | nothing better: a restart is not ours to decide there |

## Capabilities

### New Capabilities

- `2k8s-edge/host-software`: how the files of a release, the settings of the cluster, and containerd and runc are kept up to
  date on edge hosts.

### Modified Capabilities

- none: `2k8s-edge/node-lifecycle` is not a main spec yet. Its rules for versions hold for the two new ones too.

## Impact

- `internal/agent`: files of a release, settings, containerd. `deploy/node`: embedded into `2k8s-kube-api`; `join.sh reset`.
- `api/edge/v1alpha1`: two optional versions, CRD. `internal/controller/upgrade`: which nodes can get them.
- `deploy/node/rbac.yaml`: nodes may read `node-settings` and the public CAs. The hub gets no new right.
- `deploy/kubeedge/convert.sh`: a revert must first give containerd back to the host.
- One more release workflow, for containerd and runc. Docs: `docs/releases.md`, `deploy/node/README.md`.

## Out of scope

- The kernel, packages of the distribution, firewall, sysctls, CNI folders: the owner's host step does those.
- containerd's own config: the host's owner keeps it. We only check that the new containerd takes it.
- `NODE_NAME`, labels, taints, `RESOLV_CONF` and the proxy: they belong to the node or its site, not to the cluster.
- A new CA in the core. Part 2 brings a changed CA to the nodes; changing it is a procedure of the cluster's owner.
