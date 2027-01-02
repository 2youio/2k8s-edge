# 2k8s-edge/kubernetes-conformance Specification

## Purpose

How the conformance of edge nodes is measured with the upstream tests, and which exceptions are allowed.

## Requirements

### Requirement: The upstream tests run on the edge
The runner SHALL run the unmodified conformance tests of the cluster's Kubernetes version, and every
test pod that is not bound to a node by its test SHALL run on nodes of the chosen kind.

#### Scenario: Edge nodes as target
- **WHEN** the runner is started for 2k8s-edge nodes on a cluster that also has core and KubeEdge nodes
- **THEN** no test pod is scheduled on a core or KubeEdge node, and the report names the nodes used

#### Scenario: Version of the tests
- **WHEN** the cluster runs Kubernetes 1.34
- **THEN** the tests are those of the same 1.34 release

#### Scenario: Too few nodes
- **WHEN** the cluster has fewer Ready nodes of the chosen kind than the tests need
- **THEN** the runner says so before it changes anything

### Requirement: The cluster is put back
Whatever the runner changes on the cluster SHALL be undone when it ends, fails or is interrupted, and a
later run SHALL undo what an earlier one could not.

#### Scenario: Interrupted run
- **WHEN** the runner is stopped in the middle of the tests
- **THEN** its taints and namespaces are gone

#### Scenario: Runner killed
- **WHEN** the runner is killed and started again with its clean-up command
- **THEN** the taints and namespaces of the killed run are removed, and nothing else is

### Requirement: Exceptions are explained and checked
Every test that is allowed to fail SHALL be listed with its full name, a reason and the decision or
issue behind it. A failing test that is not listed SHALL fail the run. A listed test that passes, or
that the suite no longer has, SHALL be reported. So SHALL be the tests of a profile that the suite does not have.

#### Scenario: Unlisted failure
- **WHEN** a test fails that is not on the list
- **THEN** the run fails and the report names the test

#### Scenario: Exception no longer needed
- **WHEN** a listed test passes
- **THEN** the report asks to remove it from the list

#### Scenario: Skips of KubeEdge
- **WHEN** a test that KubeEdge's own runner skips is run on a 2k8s-edge node
- **THEN** the report shows its result beside that fact

### Requirement: Runs can be compared
The report SHALL show, by test, the results of two or more runs, and SHALL tell a failure on the edge
only from one that core nodes have too.

#### Scenario: Failure on both
- **WHEN** a test fails on 2k8s-edge nodes and on core nodes of the same cluster
- **THEN** it is reported as a problem of the cluster, not of the edge

#### Scenario: Before and after
- **WHEN** runs for KubeEdge nodes and for 2k8s-edge nodes are compared
- **THEN** the report lists the tests that only one of them passes

### Requirement: Kubernetes' other tests run on the edge too
The runner SHALL have the profiles `apps`, `network`, `node` and `storage`, each with the upstream tests of that SIG that are not conformance tests. The requirements on placement, the clean-up, exceptions and
comparison SHALL hold for them as for conformance. A test that a profile leaves out SHALL be so by a rule or an entry that states the reason.

#### Scenario: Profile of a SIG
- **WHEN** the runner is started with the profile `storage`
- **THEN** it runs the storage tests that are not conformance tests, on the edge nodes only, and reports them

#### Scenario: Test that needs what the cluster lacks
- **WHEN** a test needs a cloud provider, ssh to the nodes or a feature gate that is off
- **THEN** the profile leaves it out, and the report says how many tests were left out by which rule

#### Scenario: Kept apart from conformance
- **WHEN** a test of these profiles fails
- **THEN** no document counts it among the conformance tests
