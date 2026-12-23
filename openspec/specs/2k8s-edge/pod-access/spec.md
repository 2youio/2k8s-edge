# 2k8s-edge/pod-access Specification

## Purpose

How the apiserver reaches pods on edge nodes, and how those pods reach the Kubernetes API as `kubernetes.default`.

## Requirements

### Requirement: The apiserver reaches pods on edge nodes
Where it is turned on, `2k8s-hub` SHALL carry a connection of the kube-apiserver to a pod in the podCIDR of an edge node through that node's
tunnel, whether the apiserver dialled the pod's address or that of a Service which kube-proxy has translated. It SHALL need no flag of the apiserver.

#### Scenario: Webhook on an edge node
- **WHEN** a validating webhook's only pod runs on an edge node behind NAT, and an object it matches is created
- **THEN** the apiserver calls the webhook and obeys its answer

#### Scenario: Aggregated API
- **WHEN** the only pod of an `APIService` runs on an edge node
- **THEN** it becomes `Available`, and its API answers

#### Scenario: Proxy to a pod
- **WHEN** `kubectl get --raw /api/v1/namespaces/<ns>/pods/<pod>:8080/proxy/` names a pod on an edge node
- **THEN** the pod's answer is returned

#### Scenario: Node without a tunnel
- **WHEN** the endpoint that was picked is on an edge node that is disconnected
- **THEN** the connection ends at once, and the hub's log names the node

#### Scenario: No hub on the host
- **WHEN** the hub of the host restarts
- **THEN** connections to pods of edge nodes end at once, until it is back

### Requirement: Only pods are opened
On an edge node, `2k8s-kube-api` SHALL connect such streams only to pods of its own node that have an address of their own. On the control plane's hosts only
the hosts' own processes SHALL be led to the hub, and only for podCIDRs of edge nodes within the configured ranges.

#### Scenario: Port of the host
- **WHEN** a stream asks for the edge host's ssh port, its address in the podCIDR, its loopback address or a machine in the site's network
- **THEN** it is refused, and a metric counts it

#### Scenario: Pod of the core
- **WHEN** a pod of the core or another machine sends to an edge pod's address through a control plane host
- **THEN** it does not get to the hub

#### Scenario: Claimed podCIDR
- **WHEN** a node makes its Node with a podCIDR that overlaps another Node's, or is outside of the configured ranges
- **THEN** it gets no connections for it, and the other node keeps its own

#### Scenario: Turned off
- **WHEN** the cluster has not turned pod access on
- **THEN** nothing on the hosts is changed, and only the kubelet's port can be reached, as before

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

#### Scenario: Files of the pod
- **WHEN** a pod on an edge node reads its mounted `ca.crt`
- **THEN** it is byte for byte what ConfigMap `kube-root-ca.crt` has in the cluster

### Requirement: The cluster signs what pods are shown
The certificate for `kubernetes.default` on an edge node SHALL be signed by the cluster, on a request of that node. Its key
SHALL be made on the node and SHALL NOT leave it. The signer SHALL be a setting. `2k8s-hub` SHALL approve such a request only from the
node that it names, and only for exactly the names and the address of the Service `default/kubernetes` and the
pods' API address.

#### Scenario: Another name
- **WHEN** an edge node asks for these names and one more, such as that of the apiserver's load balancer or of another Service
- **THEN** the request is denied, with the reason

#### Scenario: Kubelet's request
- **WHEN** a kubelet's request for its own serving certificate has a name or the address of `default/kubernetes`
- **THEN** it is denied

#### Scenario: Somebody else asks
- **WHEN** a user, a core node, or an edge node in the name of another one asks for these names
- **THEN** `2k8s-hub` does not approve it

#### Scenario: Signer that does not fit
- **WHEN** the signer does not sign, or signs with a CA that is not in `kube-root-ca.crt`
- **THEN** the condition `edge.2you.io/PodCertificates` of the hub's Pod is False and says so, and the node does not serve that certificate, but one that it still has

### Requirement: No other certificate stands in
Without a valid certificate of the cluster for `kubernetes.default`, `2k8s-kube-api` SHALL fail connections of pods in the
handshake, and SHALL log why. It SHALL renew the certificate well before its end, and SHALL export when it expires.

#### Scenario: Not signed yet
- **WHEN** a pod connects before the cluster has signed the node's first certificate, online or offline
- **THEN** the handshake fails, and no certificate is shown

#### Scenario: Start offline
- **WHEN** a node that has its certificate starts without a way to the core
- **THEN** pods connect as before

#### Scenario: Expired offline
- **WHEN** the certificate expires while the node is offline
- **THEN** new connections of pods fail, everything else on the node goes on, and the node gets another certificate once it is connected
