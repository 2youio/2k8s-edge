# Design

Cross-stage decisions are D1–D17 in the reference. Marks: [v] checked, [i] inferred, [?] open.

## A1 — From the apiserver to the hub

What the apiserver dials [v: Kubernetes 1.37.4]:

| For | Address | Source |
|---|---|---|
| Proxy to a pod | the pod's | `pkg/registry/core/pod/strategy.go` |
| Proxy to a Service | that of an endpoint that it picks itself | `pkg/registry/core/service/storage` |
| Webhooks, aggregated APIs | the Service's ClusterIP; an endpoint's with `--enable-aggregator-routing` | `cmd/kube-apiserver/app/server.go`, `resolvers.go` |

A ClusterIP becomes a pod's address on that host, by kube-proxy's DNAT in the hook output. The kernel translates the
destination of a connection once: a redirect to the hub, as S14 has for the kubelets, never sees the pod's address, whether its chain is before
or after kube-proxy's. Tried in network namespaces with the rules of kube-proxy in iptables and nftables mode [v]:

| Way | Pod's address dialled | ClusterIP dialled |
|---|---|---|
| Redirect, before or after kube-proxy | arrives | times out |
| **Mark after kube-proxy, a route to loopback for the mark, TPROXY to a socket there** (chosen) | arrives | arrives, with the pod's address as the socket's own; `SO_ORIGINAL_DST` has the ClusterIP |

- No second translation is needed, and no flag of the apiserver. The answers go back through kube-proxy's entry in conntrack.
- The mark is set by a chain of type `route` in the hook output, so only what the host's processes send is concerned. Packets of pods and of
  other hosts have no mark, and take the way they had [v].
- The nftables table belongs to the process that made it and goes with it. The rule and the route stay after a hard kill, but without a
  mark nothing uses them [v].
- Not tried: kube-proxy's IPVS mode, Cilium in place of kube-proxy, which translates when a process connects [i: then it is as with a pod's address].

**Who does what.** The socket needs `IP_TRANSPARENT`, and so `NET_ADMIN`, which the hub does not have. The container `redirect`
opens it and hands it to the hub over a Unix socket in a volume of their Pod. The hub tells it the podCIDRs of the edge nodes; it takes only
those within `--pod-ranges`, so that a hub that was taken over does not get the host's other connections. While no hub has the socket, connections
end at once. Only a new `redirect` marks nothing until a hub has told it the podCIDRs; until then they time out.

**From an address to a node.** The podCIDR of an edge Node has it. A podCIDR does not change, so S14's `catchUp` is not needed. A node may write it when it makes
its Node: hence the ranges, and hence of those that overlap that of the oldest Node counts, whatever a Node says it is.

| Not chosen | Why |
|---|---|
| The hub picks an endpoint of the Service itself, as planned at first | needs a rule for the ClusterIP of each Service that has an endpoint on an edge, kept in step with kube-proxy |
| `--enable-aggregator-routing` | a flag, which managed control planes and many clusters do not have |
| Addresses of edge pods as the host's own | pods of the core would reach the host's ports by them |

**Endpoints on core and edge.** kube-proxy or the apiserver picks, and the hub cannot see what else there was. An endpoint on a node that is away goes when
the node is `NotReady`.

## A2 — What this opens, and what it must not

The hub can then reach pods, not only kubelets, and a pod often speaks plain HTTP. So:

- it is off unless `--pod-ranges` is set, and then nothing on the hosts is changed;
- only processes on the control plane's hosts get in, as with S14's way to the kubelets;
- the edge connects only to the address of a pod that the apiserver has on this node and that has not ended, found in the
  kubelet's own watch: not to the host's address in the podCIDR, nor to one that no pod has, which the host would send to the site's network;
- NetworkPolicies hold for these connections as for others from the node itself [?: what each CNI makes of them].

The edge has no switch of its own: it does what the hub at the other end of its tunnel asks, within these limits.

**Pods on the host's network stay out of reach.** Their address is the `InternalIP` that their node reports. S14 leads one port of all addresses to the hub, which
nothing else uses; here it would be all ports, and a node could claim the address of any server that the control plane dials.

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
  approved [v: tried on EKS 1.35 with the subject, names and addresses that a node asks for: all kept, valid a year, good
  against the CA in `kube-root-ca.crt`]. `2k8s-hub` then needs the right to approve for that signer.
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
