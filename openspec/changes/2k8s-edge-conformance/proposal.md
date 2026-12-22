# Proposal

Stage S13 of `openspec/reference/2k8s-edge/README.md` (R3, R9; decisions D3, D6). The runner needs no
other stage. A run needs a cluster with 2k8s-edge nodes: S2, S3 and S5, and S6 for its exceptions.

## Why

2k8s-edge claims that an edge node is an ordinary Kubernetes node: a stock kubelet behind a tunnel.
Kubernetes has a test suite for exactly that claim, the tests marked `[Conformance]`. The acceptance
suite in 2k8s checks our own promises (offline, site-local, no ghosts), and task 4.3 of S4 checks the
edge API. Neither checks pods, probes, hooks, volumes, Services and rollouts on an edge node.

KubeEdge has a runner for the same tests. It taints the other nodes, so that every test pod lands on
the edge, and skips 23 entries [v: `build/conformance` of kubeedge `master` at 116fd32b0], among them
pod-to-pod and pod-to-node traffic, exec hooks, API tokens in pods and StatefulSet rollouts. Its CI
also leaves out `[Serial]`. It is not in the Certified Kubernetes list [v: `cncf/k8s-conformance`, v1.28
to v1.35]. Which of those 23 pass on 2k8s-edge is a direct measure of what the replacement gains.

## What Changes

- **A runner** in this repository that runs the upstream conformance image of the cluster's own
  Kubernetes version with every test pod on 2k8s-edge nodes, and puts the cluster back afterwards,
  also when it is interrupted.
- **Three profiles:** `quick` (a few minutes, for a change), `conformance` (all `[Conformance]` tests that
  can run in parallel) and `serial` (the `[Serial]` and `[Disruptive]` ones, only on a cluster made for
  it).
- **Targets:** 2k8s-edge nodes, KubeEdge nodes or core nodes of one cluster, so that a failure can be
  told apart from one the cluster has everywhere.
- **A list of exceptions**, each with its reason and the decision behind it. There is no silent skip:
  an excepted test still runs where it can, and one that passes is reported as an exception to remove.
- **A report** that compares runs: 2k8s-edge against core, against KubeEdge, against the last run.

Not a goal: the Certified Kubernetes mark. It is given to whole distributions that pass every test with
nothing skipped, and site-local endpoints (D6) contradict some of them.

## Capabilities

### New Capabilities

- `2k8s-edge/kubernetes-conformance`: how conformance on edge nodes is measured, and which exceptions
  are allowed.

### Modified Capabilities

None.

## Impact

- `tests/conformance/`: the runner, the exceptions, the comparison and their unit tests.
- A run taints nodes for up to two hours or so [i], creates namespaces and pulls the test images, from
  `registry.k8s.io` and others, on the edge nodes. It is for dev clusters only.
- The 2k8s side (a Jenkins parameter to run it) belongs to the acceptance suite's change there.
