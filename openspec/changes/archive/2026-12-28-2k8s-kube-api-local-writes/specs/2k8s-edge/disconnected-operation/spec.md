## MODIFIED Requirements

### Requirement: Writes are refused, not queued
While the tunnel is down, `2k8s-kube-api` SHALL answer a write with `503` and `Retry-After`,
and SHALL NOT replay it later. Only the kubelet's TokenRequest can get an answer, as above, the creation of an object that exists, as below, and what
`2k8s-edge/offline-writes` names. Only the writes that `2k8s-edge/local-writes` keeps SHALL be delivered later. The refusal of the kubelet's patch of a pod's status SHALL have no
`Retry-After`.

#### Scenario: Status after reconnect
- **WHEN** the tunnel comes back after an outage
- **THEN** the node and its pods' status in the cluster are current within 1 minute, from the kubelet's own retries
