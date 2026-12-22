# Design

Cross-stage decisions are D1–D17 in the reference. Marks: [v] checked, [i] inferred, [?] open.

## A1 — From an address to a node

| Target the apiserver asks for | Edge node found by |
|---|---|
| Pod address | the node whose `spec.podCIDR` has it |
| Service address, as for webhooks and aggregated APIs unless the apiserver routes to endpoints itself [i: `--enable-aggregator-routing`] | a ready endpoint the hub picks; its `nodeName` |
| Endpoint of a `hostNetwork` pod | the endpoint's `nodeName`; its address may repeat between sites, so it is never used to find the node |

The hub picks an endpoint on the core when there is one. It is nearer, and works when edges are away.

## A2 — What this opens, and what it must not

The hub can then reach pods, not only kubelets, and a pod often speaks plain HTTP. So:

- only the apiserver may ask, over the ways of S3 and S14, which nobody else can use;
- the edge connects only to addresses in its own `podCIDR`, or to a port that a `hostNetwork` pod of an
  endpoint uses; never to other ports of the host, loopback, or the site's network;
- a cluster can turn it off, and then has S3's rule;
- NetworkPolicies still hold for pods as they do for connections from their own node [?: what each CNI
  makes of them].

A hub that is taken over could read plain HTTP between the apiserver and edge pods. Webhooks and
aggregated APIs use TLS, checked by the apiserver.

## B1 — Whose certificate `kubernetes.default` shows

Clients check the certificate for `kubernetes.default.svc` or the Service's address, against
`ca.crt` in their token volume.

| Option | For | Against |
|---|---|---|
| **A certificate of the cluster's CA for the Service's names, on every edge** (chosen, as OpenYurt does [v: `pkg/yurthub/certificate/server/server.go`, v1.7.0]) | nothing in a pod differs; every client that trusts the cluster trusts the node | one stolen from an edge passes for the apiserver to any pod until it expires (against R16) |
| A CA made on each node, added to `ca.crt` as the kubelet reads the ConfigMap (built first, then replaced) | its key is of no use elsewhere | a pod's `ca.crt` differs from ConfigMap `kube-root-ca.crt`; the conformance test "should mount an API token into pods" compares them byte for byte [v: `test/e2e/auth/service_accounts.go`, v1.37.4; it failed in CI]. Programs that pin the cluster's CA fail |
| Passing the bytes through the tunnel to the real apiserver | no certificate at all | no cache, no reads offline, no site filter |

Decided 2026-12-22, with the weakness of the first row accepted: full conformance (goal 2) and pods
that find nothing special weigh more. What limits it: the thief must also redirect the traffic of the
pods he wants to deceive, and the certificate ends.

### The request

- A CertificateSigningRequest of the node: key made on the node, CN `system:node:<name>` and O `system:nodes`, as
  `kubernetes.io/kubelet-serving` demands [v: `ValidateKubeletServingCSR`], usages of a server only. Names: `kubernetes`,
  `kubernetes.default`, `kubernetes.default.svc`, that with the kubelet's `clusterDomain`; addresses: the Service's and
  169.254.20.11. client-go's certificate manager keeps it on disk and renews it.
- The node asks only when it knows its name, the Service and the domain, so it never has a certificate for less.
- `2k8s-hub` approves it if the requester is the edge node in the subject, and the names and addresses are exactly these. The
  Service's address it reads itself. The domain it knows from the apiserver's own certificate, which has that name on kubeadm,
  k3s and MicroK8s [v: `pki_helpers.go`, `deps.go`, `csr.conf.template`]. Of the apiserver's other names, such as that of a load
  balancer, a node gets none.
- It must hold nothing else, not even what Go's parser passes over: a signer other than kube-controller-manager may copy it.
- A request is one for pods by the name `kubernetes.default.svc`. All others of that signer are kubelets', which
  get neither that name, nor the Service's address, nor a link-local one, as before.

### The signer

| | Signs `kubernetes.io/kubelet-serving` with | In `kube-root-ca.crt` |
|---|---|---|
| kubeadm | `ca.crt`, also `--root-ca-file` [v: `controlplane/manifests.go`]; nothing with an external CA, whose key it does not have | yes |
| k3s | its server CA, and with its client CA only client certificates [v: `pkg/daemons/control/server.go`] | yes, the server CA |
| MicroK8s | `ca.crt` for everything, also `--root-ca-file` [v: `default-args/kube-controller-manager`] | yes |
| EKS | only for the addresses and names of an EC2 instance [v: AWS' docs, aws/containers-roadmap#1604] | – |

- So the signer is a setting, of the hub and of the nodes: `--pod-signer`. On EKS `beta.eks.amazonaws.com/app-serving` signs what is
  approved [v: tried on EKS 1.35 with SAN IP 169.254.20.11: valid a year, good against the CA in `kube-root-ca.crt`; DNS names
  were not tried, AWS' docs honour them]. `2k8s-hub` then needs the right to approve for that signer.
- Others use such a signer too: the hub leaves requests alone there that are not a node's for these names.
- A signer must keep the subject and all names of a request: client-go's manager asks again at once for what is missing.
- A signer with another CA is noticed twice: the node checks each new certificate against the CA of the cluster, takes none that
  pods would refuse, keeps the one it has and asks again after an hour; and the hub's check `PodCertificates` says so.

### When there is none

Before the first is signed, and after the last has expired, the handshake fails with a TLS alert. The
certificate of the other listener would only tell pods of an unknown authority. The renewal comes
after 70 to 90% of the life, so a year's certificate has 36 days left at least, as the kubelet's own (S7, O1).

### A node that is gone

The hub deletes its requests, and approves none as long as there is no Node. What it has stays good until it expires: Kubernetes has no
revocation. A host that reaches the apiserver itself, not through the hub, can make its Node again while its kubelet's
certificate is valid [i], as with any kubelet, and ask once more. `docs/requirements.md` says what an operator can do.

### Pods on the host's network

kube-proxy's rules hold there too, so in-cluster config works. What must run before kube-proxy uses
`https://127.0.0.1:10550` with the CA in `2k8s-kube-api-ca`, as before.

## B2 — The address pods use

A second listener, on a link-local address of a dummy interface: 169.254.20.11:10550, `--pod-listen`.

- Pods reach any address of their host over their default route, with any CNI; the node's DNS is found the same way.
- No router forwards link-local addresses. But Linux takes a packet for any of its addresses on any
  interface, and answers ARP for it, so a neighbour in the site's network can connect [v: test in network
  namespaces]. The listener therefore closes, before TLS, every connection that is not from the host, from
  the Node's podCIDR, or from an address with a route of its own on an Ethernet link that leads to single addresses only.
  The last is for CNIs with addresses of their own, such as Calico's IPAM. The sender of an established TCP
  connection cannot be made up from beside the path. A VPN's link is no Ethernet, unless it bridges one (tap).
- No firewall rule and no CNI setting is needed. A firewall that is there must let pods in.
- The apiserver refuses link-local addresses in Endpoints and EndpointSlices [v: `ValidateEndpointIP`], so what a client
  has read here cannot be written back.
- This listener asks for no client certificate, so nobody is the kubelet there, and it has no metrics; `/healthz` is open to pods, as an apiserver's is.

| Rejected | Why |
|---|---|
| The node's `InternalIP` | the site's network reaches it; S14 changes what it is |
| `127.0.0.1` with a rule and `route_localnet` | depends on kube-proxy, and opens other local ports to neighbours |
| Dropping by an nftables rule | which interface is the pods' depends on the CNI; state on the host to clean up |

## B3 — The Service on an edge node

The Service `default/kubernetes` stays as it is: pods have its ClusterIP in their environment and DNS. Every client
of `2k8s-kube-api` sees one endpoint in its EndpointSlice and Endpoints, ready, the listener's address and
port under the same port name; kube-proxy takes port and address from there [v: `endpointslicecache.go`], in any mode.

- The site filter makes no difference: these objects have neither node nor zone, and the apiserver's
  address leads nowhere from an edge.
- Changes of the real apiservers' addresses are no event for clients.
- An IPv6 slice goes through the site filter as before: the listener has an IPv4 address.
- The issuer's discovery document names the apiserver's own address for the keys by default. Pods get
  `kubernetes.default.svc` there instead, if it is an IP address; a name that someone chose stays.

## For part A

- The apiserver writes an EndpointSlice for itself with neither node nor zone: the hub must not take it for an
  endpoint on an edge, nor on the core by its `nodeName`.
- Nothing of part B is in the way: the pods' listener is reached only from the node, and the
  podCIDR check in `internal/kubeapi/podaccess` is what A2 needs for targets.
