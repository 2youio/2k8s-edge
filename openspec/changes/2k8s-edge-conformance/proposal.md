# Proposal

Stage S13 of `openspec/reference/2k8s-edge/README.md` (R3, R9; decisions D3, D6). The runner needs no
other stage. A run needs a cluster with 2k8s-edge nodes: S2, S3 and S5, and S6 for its exceptions.

## Why

2k8s-edge claims that an edge node is an ordinary Kubernetes node: a stock kubelet behind a tunnel.
Kubernetes has a test suite for exactly that claim, the tests marked `[Conformance]`. The cluster tests of this
repository check our own promises (offline, site-local, upgrades), and task 4.3 of S4 the edge API. Neither
checks pods, probes, hooks, volumes, Services and rollouts on an edge node.

KubeEdge runs the same tests on its nodes, with a list of skips [v: `build/conformance` of kubeedge `master` at
116fd32b0]. The runner here marks these tests, so that runs on nodes of both kinds can be compared.

## What Changes

- **A runner** in this repository that runs the upstream conformance image of the cluster's own
  Kubernetes version with every test pod on 2k8s-edge nodes, and puts the cluster back afterwards,
  also when it is interrupted.
- **Three profiles:** `quick` (a few minutes, for a change), `conformance` (all `[Conformance]` tests that
  can run in parallel) and `serial` (the `[Serial]` and `[Disruptive]` ones, only on a cluster made for
  it).
- **Targets:** 2k8s-edge nodes, KubeEdge nodes or core nodes of one cluster, so that a failure can be
  told apart from one the cluster has everywhere. The full runs are on edge nodes; core nodes get only
  a test that fails there for no clear reason.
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
  `registry.k8s.io` and others, on the edge nodes. It is for test clusters only.
- CI runs `quick` on kind 1.37.
