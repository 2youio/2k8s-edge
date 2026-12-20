## ADDED Requirements

### Requirement: Running workloads survive 24 hours without the core
While an edge node's tunnel is down for up to 24 hours, its running pods SHALL keep running and
serving, its containers that exit SHALL be restarted in the same sandbox, and the core SHALL NOT
evict them.

#### Scenario: 24-hour partition
- **WHEN** an edge node's tunnel is down for 24 hours
- **THEN** every pod that ran before still runs, with no restart caused by the outage, and after reconnect no pod of the node is deleted by the core

#### Scenario: Longer than the autonomy
- **WHEN** the tunnel stays down past the node's autonomy period
- **THEN** the core evicts the pods that do not tolerate it, as for any unreachable node

### Requirement: Pods bound to edge nodes tolerate the outage
2k8s-hub SHALL add `NoExecute` tolerations of `node.kubernetes.io/unreachable` and
`node.kubernetes.io/not-ready` with `tolerationSeconds` equal to the node's autonomy (label
`edge.2you.io/autonomy-seconds`, default 86400) to every pod bound to an edge node that tolerates
them for less, unless the pod carries `edge.2you.io/autonomy: "false"`.

#### Scenario: Deployment pod on an edge node
- **WHEN** a Deployment pod is bound to an edge node
- **THEN** within 10 s it tolerates `unreachable` and `not-ready` for 86400 s

#### Scenario: Pod opts out
- **WHEN** the pod carries `edge.2you.io/autonomy: "false"`
- **THEN** its tolerations are not changed

### Requirement: Platform pods keep API reads for 24 hours
While the tunnel is down, every client on the node SHALL get cached reads with a token that is
valid by its signature against the cached JWKS, its issuer, audience and expiry, also a token
first seen offline. A token whose `exp` has passed SHALL get `401`.

#### Scenario: Rotated token offline
- **WHEN** the kubelet hands a pod a new token while the tunnel is down, and the pod lists Services with it
- **THEN** it gets the cached list for its ServiceAccount

#### Scenario: Expired token
- **WHEN** a client sends a token past its `exp`
- **THEN** it gets `401`

### Requirement: A node restarts without the core
`2k8s-kube-api` SHALL start and serve from its disk cache with no tunnel. Offline, it SHALL answer a
kubelet TokenRequest with the last token issued for the same pod UID, ServiceAccount and audience
while that token has more than 1 hour left. The kubelet SHALL then start the node's hostNetwork
pods from the cache.

#### Scenario: Reboot during an outage
- **WHEN** an edge node reboots 20 hours into an outage
- **THEN** `2k8s-kube-api`, the kubelet and the node's hostNetwork pods (kube-proxy-edge-nftables, calico-node-edge, gobgp) are running again within 5 minutes, with their tokens mounted

#### Scenario: Pod-network pod after a reboot offline
- **WHEN** a pod on the pod network needs a new sandbox while the tunnel is down
- **THEN** it waits for Calico IPAM until the tunnel is back, and is started then

### Requirement: Writes are refused, not queued
While the tunnel is down, `2k8s-kube-api` SHALL answer every write with `503` and `Retry-After`,
and SHALL NOT store or replay it later.

#### Scenario: Status after reconnect
- **WHEN** the tunnel comes back after an outage
- **THEN** the node and its pods' status in the cluster are current within 1 minute, from the kubelet's own retries
