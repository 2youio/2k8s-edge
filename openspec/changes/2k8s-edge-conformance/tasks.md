# Tasks

## 1. Checks first

- [x] 1.1 How the conformance image of the cluster's version is run and told which nodes to use; what it assumes of a cluster (number of nodes, host ports, NodePorts reachable from the runner)
- [x] 1.2 List the `[Conformance]` tests of 1.34 by what they need: several nodes, node addresses, exec, `[Serial]`, `[Disruptive]`; expected exceptions from D6 and from edges behind NAT (`suite-v1.34.tsv`, `exceptions.yaml`)

## 2. Runner

- [x] 2.1 Choice of the target nodes, placement of the test pods, clean-up on end, on interrupt and by command
- [x] 2.2 Profiles `quick`, `conformance`, `serial`; timeouts; results and logs kept
- [x] 2.3 Exceptions file and its checks
- [x] 2.4 Report and comparison of runs, with KubeEdge's skips marked
- [x] 2.5 The names of `quick` for newer suites than 1.34's, whose tags differ (`untagged`): the jobs "kind 1.34, conformance" and "kind 1.37, conformance" have 27 passed, 0 not run

## 3. Tests without a cluster

- [x] 3.1 Unit tests for each scenario against recorded results and an in-memory apiserver; every exception's name exists in the suite (dry run)

## 4. Runs on clusters

- [x] 4.1 `quick` in CI on kind 1.37, as a job that must pass: 9 passed, 0 failed
- [x] 4.2 `conformance` and `serial` on two edge nodes of one site (workflow `conformance`, with routes between the nodes' pods in place of a CNI that connects them). Not on core nodes: only a test that fails on the edge for no clear reason is run on ordinary nodes too
- [x] 4.3 Settle each failure: fixed, or an exception with its reason. `generation` (D7) is an exception, unless pods stay for 300 s at most; endpoints with neither node nor zone are shown now (D6)
- [x] 4.4 The full run before a release (26.12.0-rc1)
