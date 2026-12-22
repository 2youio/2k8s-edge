## ADDED Requirements

### Requirement: The apiserver reaches pods on edge nodes
Where it is turned on, `2k8s-hub` SHALL carry a connection of the kube-apiserver to a pod on an edge
node, or to a Service whose ready endpoints are there, through that node's tunnel. Edge nodes with equal
addresses SHALL NOT be mixed up.

#### Scenario: Webhook on an edge node
- **WHEN** a validating webhook's only pod runs on an edge node behind NAT, and an object it matches is created
- **THEN** the apiserver calls the webhook and obeys its answer

#### Scenario: Proxy to a pod
- **WHEN** `kubectl get --raw /api/v1/namespaces/<ns>/pods/<pod>:8080/proxy/` names a pod on an edge node
- **THEN** the pod's answer is returned

#### Scenario: Endpoints on core and edge
- **WHEN** a Service has ready endpoints on a core and an edge node
- **THEN** the hub uses the one on the core

#### Scenario: Node without a tunnel
- **WHEN** the only endpoint is on an edge node that is disconnected
- **THEN** the connection fails at once, with an error that names the node

### Requirement: Only pods are opened
On an edge node, `2k8s-kube-api` SHALL connect such streams only to pods of its own node. Connections
from anyone but the kube-apiserver SHALL be refused.

#### Scenario: Port of the host
- **WHEN** a stream asks for the edge host's ssh port, its loopback address or a machine in the site's network
- **THEN** it is refused, and a metric counts it

#### Scenario: Turned off
- **WHEN** the cluster has not turned pod access on
- **THEN** only the kubelet's port can be reached, as before

### Requirement: Pods reach the API as kubernetes.default
A pod on an edge node that uses in-cluster configuration SHALL reach the node's `2k8s-kube-api`, with
its own credentials, while the tunnel is up and while it is down.

#### Scenario: In-cluster config
- **WHEN** a pod on the pod network of an edge node lists its namespace's ConfigMaps with client-go's in-cluster config
- **THEN** it gets them, and the apiserver sees the pod's ServiceAccount

#### Scenario: Offline
- **WHEN** the tunnel is down and the pod lists them again
- **THEN** it gets the cached list

#### Scenario: Names
- **WHEN** a client in the pod connects by the Service's address, `kubernetes`, `kubernetes.default`, `kubernetes.default.svc` or that with the cluster's domain
- **THEN** the certificate is good for it, against the pod's `ca.crt`

#### Scenario: With and without a site
- **WHEN** the node is in a site, in none, or not known yet
- **THEN** the only endpoint of `default/kubernetes` that its clients see is the node's own `2k8s-kube-api`

#### Scenario: Machine in the site's network
- **WHEN** a machine beside the node sends to the pods' API address through the node
- **THEN** its connection is closed before TLS begins

#### Scenario: Pod from before
- **WHEN** a pod runs since before its node had this
- **THEN** the kubelet gets the changed `kube-root-ca.crt` on the watch it resumes, and brings the pod's `ca.crt` up to date

### Requirement: A node cannot pass for the apiserver elsewhere
The key of the certificate that an edge node shows for `kubernetes.default` SHALL be made on that node
and SHALL NOT leave it. Nothing outside the node SHALL trust it.

#### Scenario: Stolen key
- **WHEN** the key of one edge node is used to serve `kubernetes.default.svc` to a pod on another node or on the core
- **THEN** the pod's client refuses the certificate

#### Scenario: ConfigMap in the API
- **WHEN** an operator reads `kube-root-ca.crt` through the kube-apiserver
- **THEN** it has the cluster's CA only

#### Scenario: Reads of the kubelet
- **WHEN** the kubelet gets, lists and watches `kube-root-ca.crt`, in JSON or protobuf
- **THEN** all three have the node's CA after the cluster's, at the resourceVersion that the apiserver gave

#### Scenario: Written back
- **WHEN** a client on the node writes a ConfigMap that holds the node's CA
- **THEN** it is refused on the node, and the apiserver does not get it
