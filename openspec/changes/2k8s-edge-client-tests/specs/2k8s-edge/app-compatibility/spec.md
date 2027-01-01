## ADDED Requirements

### Requirement: Common API clients work against the node's API
The tests of the Kubernetes clients for Python, Java (`kubernetes-client` and `fabric8`), Rust (`kube-rs`) and Go SHALL run in pods on an edge node with in-cluster configuration, which leads them to the node's `2k8s-kube-api`.

#### Scenario: The client's own tests
- **WHEN** the tests of a client run on an edge node
- **THEN** they pass but for listed exceptions, and the report shows that the requests went to the node's `2k8s-kube-api`

#### Scenario: Informer through an outage
- **WHEN** a client's informer runs while the link is cut, objects change and are deleted on the core, and the link comes back
- **THEN** within 2 minutes the informer's store is what the core has, without a restart of the client

#### Scenario: Start while offline
- **WHEN** a client that has listed and watched objects before starts again while the link is cut
- **THEN** its informer is in sync, with the objects of before

#### Scenario: Leader election
- **WHEN** a client holds a lease and the link is cut, and comes back
- **THEN** it gives the leadership up while offline, and one client leads again after the reconnect
