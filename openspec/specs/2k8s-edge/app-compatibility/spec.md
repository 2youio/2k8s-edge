# 2k8s-edge/app-compatibility Specification

## Purpose

Which apps and test suites of other projects are tried on edge nodes, how, and what counts as passed.

## Requirements

### Requirement: An app runs on the edge from one file
The runner SHALL install an app of a pinned version as its file says, with all its pods on the chosen edge nodes, and SHALL run the project's own tests unchanged, or the short test of the
file. It SHALL run on a test cluster only, which the caller confirms.

#### Scenario: App with a suite
- **WHEN** the runner is started for cert-manager
- **THEN** that version is installed on the edge nodes, its own e2e tests run against it, and the report has each test's result and the nodes used

#### Scenario: App without a suite
- **WHEN** the runner is started for an app that has only a short test
- **THEN** data is written, the pod is restarted, and the data is read again

#### Scenario: Missing need
- **WHEN** the cluster lacks what the file says the app needs
- **THEN** the app is not installed, and the report says what is missing

### Requirement: An app is taken through an outage
For an app whose file names parts that must serve offline, the runner SHALL cut the link, kill a container, restart the node's services and restart each host in turn. After each step those parts
SHALL answer a client in the site, with the data written before, within 5 minutes. Controllers need not work before the reconnect. A client on another node than the pods that serve need have no
answer once those pods' host has restarted, as it cannot know their new addresses: the report SHALL name such clients.

#### Scenario: Host restarts
- **WHEN** a host restarts during the outage
- **THEN** the run passes only if the app answers again and the data is there, and the report has the longest time without an answer

#### Scenario: Reconnect
- **WHEN** the link is back
- **THEN** within 10 minutes the app's controllers are ready and carry out a change, its pods have the UIDs of before, and an object deleted on the core meanwhile is gone on the edge

#### Scenario: Image that cannot be used offline
- **WHEN** a container of the app has `imagePullPolicy: Always`, or its image is not on the node
- **THEN** the runner says so before it cuts the link

#### Scenario: No way to cut the link
- **WHEN** the runner is not told how to cut the link of the cluster
- **THEN** the outage test is reported as not run, not as passed

### Requirement: Failures are explained or fail the run
A failed test SHALL fail the run unless the app's file lists it with its full name, a reason and the decision or issue behind it. A listed test that passes SHALL be reported. The report SHALL tell a
failure on the edge only from one that core nodes have too.

#### Scenario: Failure on both
- **WHEN** a test fails on edge nodes and on core nodes of the same cluster
- **THEN** the report says that it is not a problem of the edge

#### Scenario: Passes the second time
- **WHEN** a test fails once and passes when it is repeated
- **THEN** the run does not fail for it, and the report names it

### Requirement: The cluster is usable after an app
When a run ends, fails or is interrupted, the runner SHALL restore the link and the nodes, and remove the app with its CRDs, webhooks and cluster roles. What it cannot tell to be the app's it SHALL name and leave.

#### Scenario: Interrupted in an outage
- **WHEN** the runner is stopped while the link is cut
- **THEN** the link is back, and no webhook of the app is left

### Requirement: Results are published
`docs/apps.md` SHALL have for each app the version, the versions of 2k8s-edge and Kubernetes, the results online and in the outage, and each exception in plain words.

#### Scenario: App that needs a setting
- **WHEN** an app works offline only with a setting that is not its default
- **THEN** the table names the setting

### Requirement: Common API clients work against the node's API
The tests of the Kubernetes clients for Python, Java (`kubernetes-client` and `fabric8`), Rust (`kube-rs`) and Go SHALL run in pods on an edge node with in-cluster configuration, which leads them to the node's `2k8s-kube-api`.

#### Scenario: The client's own tests
- **WHEN** the tests of a client run on an edge node
- **THEN** they pass, but for listed exceptions and tests left out with a reason

#### Scenario: Informer through an outage
- **WHEN** a client's informer runs while the link is cut, objects change and are deleted on the core, and the link comes back
- **THEN** within 2 minutes after the node is connected again the informer's store is what the core has, without a restart of the client

#### Scenario: Start while offline
- **WHEN** a client that has listed and watched objects before starts again while the link is cut
- **THEN** its informer is in sync, with the objects of before

#### Scenario: Leader election
- **WHEN** a client holds a lease and the link is cut, and comes back
- **THEN** it gives the leadership up while offline, and one client leads again after the reconnect
