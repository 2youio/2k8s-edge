# Tasks

## 1. Checks first

- [ ] 1.1 How the conformance image of the cluster's version is run and told which nodes to use; what it assumes of a cluster (number of nodes, host ports, NodePorts reachable from the runner)
- [ ] 1.2 List the `[Conformance]` tests of 1.34 by what they need: several nodes, node addresses, exec, `[Serial]`, `[Disruptive]`; expected exceptions from D6 and from edges behind NAT

## 2. Runner

- [ ] 2.1 Choice of the target nodes, placement of the test pods, clean-up on end, on interrupt and by command
- [ ] 2.2 Profiles `quick`, `conformance`, `serial`; timeouts; results and logs kept
- [ ] 2.3 Exceptions file and its checks
- [ ] 2.4 Report and comparison of runs, with KubeEdge's skips marked

## 3. Tests without a cluster

- [ ] 3.1 Unit tests for each scenario against recorded results and an in-memory apiserver; every exception's name exists in the suite (dry run)

## 4. Live runs on dev, when the user agrees

- [ ] 4.1 `conformance` on core nodes, KubeEdge nodes and 2k8s-edge nodes of one cluster; compare
- [ ] 4.2 Settle each failure: fixed, or an exception with its reason
- [ ] 4.3 `quick` as a step of the acceptance suite; the full run before a release
