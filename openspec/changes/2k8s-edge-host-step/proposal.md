# Proposal

> **Changed 2026-12-23:** the host step becomes an option of the script that upgrades one node; no field of an `EdgeNodeUpgrade`, and no Job of the hub. [`2k8s-edge-node-scripts`](../2k8s-edge-node-scripts/proposal.md) replaces it. What
> follows describes the code as it is until then.

Part of stage S8 of `openspec/reference/2k8s-edge/README.md` (R13, R15; decision D12). Needs the Job code of S9.
[v] checked, with how; [i] inferred; [?] open.

## Why

An `EdgeNodeUpgrade` replaces the kubelet and `2k8s-kube-api` of a node, one node at a time in each group, and stops a
group at its first failure. The owner of a cluster often has parts of their own on the same hosts: a firewall, sysctls,
kernel modules, folders of a CNI. A new build changes these too. A DaemonSet can update them without ssh, but at its own
pace: not in the order of the groups, and a failure does not stop the upgrade.

## What Changes

- **A host step**: an optional Job that `2k8s-hub` runs on each node of an `EdgeNodeUpgrade` in the node's turn, before it
  sets the target versions. The owner of the cluster supplies the pod; 2k8s-edge does not know what it does.
- **The template is one object**: PodTemplate `host-step` in the namespace `2k8s-edge-host`, which holds nothing else but
  what the step reads. Its label `edge.2you.io/host-step` is the **revision** of what the step does, such as a hash of its
  scripts.
- **An upgrade asks for a revision**: `spec.hostStep.revision`. The step runs only from a template of that revision.
- **A node is done** when it runs the target versions *and* has the revision, in a label that only the hub can write. So a
  build that changes only host parts still visits each node, and one that changes neither only gets its label.
- **A failure** of the step fails the node with the last lines of its output, and stops the group. The versions stay.
- **An offline node** is pending, as today, and gets the step in its turn when it is back.
- **Opt-in rights**: a manifest of its own, `2k8s-edge-host-step.yaml`, makes the namespace, which allows privileged pods, and
  gives the hub the right to make these Jobs, with an admission policy that allows only the template. Without it, an upgrade that asks for a step is refused.

```yaml
apiVersion: edge.2you.io/v1alpha1
kind: EdgeNodeUpgrade
metadata: {name: build-2027-02}
spec:
  build: "2027.02"
  versions: {kubelet: v1.34.2, kubeApi: 0.9.0}   # may be those that the nodes run already
  hostStep:
    revision: 3f9c1a7e
    withoutDrain: true   # nodes that keep their versions are not drained; false when unset
  groups: [...]
```

## Capabilities

### New Capabilities

- `2k8s-edge/host-step`: how the owner of a cluster has their own parts of the hosts updated in the order of an upgrade.

### Modified Capabilities

- none: `2k8s-edge/node-lifecycle` is not a main spec yet. Its requirement "Edge software is upgraded by an
  EdgeNodeUpgrade" keeps its words; the step comes before the target versions.

## Impact

- `api/edge/v1alpha1`: `spec.hostStep`, a label for the node, the CRD.
- `internal/controller/upgrade`: a phase before the target versions; when a node counts as done.
- `internal/controller/convert`: what makes and reads a Job moves to a package that both use.
- `deploy/host-step`: namespace, RBAC, admission policy, an example; one more file of a release.
- Docs: a section in `docs/releases.md`, in general terms.

## Out of scope

- What the step does, and undoing it. The kernel and packages of the distribution, unless the owner's step does them.
- containerd, and the release's own files: a proposal of their own. That may use this Job, with `evictApplications`.
- Modes `Convert` and `Revert`: a converted node gets the step from the next upgrade that has one.
