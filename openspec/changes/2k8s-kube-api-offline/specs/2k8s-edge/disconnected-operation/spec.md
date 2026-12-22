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
On 2k8s-edge nodes, Calico CNI SHALL take pod addresses from `host-local` IPAM on the node's
`spec.podCIDR`. `2k8s-kube-api` SHALL start and serve from its disk cache with no tunnel. The
kubelet SHALL then start the node's hostNetwork pods from the cache, and every other pod whose
image containerd holds, pod network included.

#### Scenario: Reboot during an outage
- **WHEN** an edge node reboots 20 hours into an outage
- **THEN** within 5 minutes `2k8s-kube-api`, the kubelet and every pod that ran before are running again with their tokens mounted, pod-network pods with addresses in the node's podCIDR

#### Scenario: Pod-network pod restarted offline
- **WHEN** a Deployment pod on the pod network is given a new sandbox while the tunnel is down
- **THEN** it gets an address from the node's podCIDR with no API write, and serves

#### Scenario: Image not on the node
- **WHEN** a pod restarted offline has `imagePullPolicy: Always`, or an image containerd does not hold
- **THEN** it waits in `ImagePullBackOff` until the tunnel is back

### Requirement: The kubelet gets the last issued token offline
Offline, `2k8s-kube-api` SHALL answer a kubelet TokenRequest with the last token issued for the
same pod UID, ServiceAccount and audience while the token's own `exp` claim is more than 1 hour
away. It SHALL NOT decide by `status.expirationTimestamp`, which for a default token says 1 hour
although the token is valid for longer.

#### Scenario: Default token after a reboot
- **WHEN** a node reboots 20 hours into an outage and runs a pod with the default token volume (`expirationSeconds: 3607`), whose token's `exp` is still more than 1 hour away
- **THEN** the pod starts with that token mounted, and its cached reads are answered

#### Scenario: Token about to expire
- **WHEN** the last issued token's `exp` is less than 1 hour away
- **THEN** the TokenRequest gets `503`, and the pod waits for the tunnel

### Requirement: Writes are refused, not queued
While the tunnel is down, `2k8s-kube-api` SHALL answer every write with `503` and `Retry-After`,
and SHALL NOT store or replay it later. The one exception, made only if Calico CNI needs it, is
the patch of a pod's `cni.projectcalico.org/podIP` annotation on this node. That patch is answered
from the cache and sent upstream on reconnect.

#### Scenario: Status after reconnect
- **WHEN** the tunnel comes back after an outage
- **THEN** the node and its pods' status in the cluster are current within 1 minute, from the kubelet's own retries
