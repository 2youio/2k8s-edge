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
| **A CA made on each node, added to `ca.crt` as the kubelet reads it** (chosen) | its key never leaves the node, and only that node's pods trust it; reads work offline | the ConfigMap a pod mounts differs from the one in the API |
| A certificate of the cluster's CA for the apiserver's names, on every edge | nothing to rewrite | one stolen from an edge passes for the apiserver everywhere (against R16) |
| Passing the bytes through the tunnel to the real apiserver | no certificate at all | no cache, no reads offline, no site filter |

A program that pins the cluster's CA some other way than `ca.crt` does not trust the node: its connection
fails. The third way is not offered beside it: before the handshake fails nobody knows that the client needs it.

How it is done:

- The CA is made at the first start, in `pods-ca.crt` and `.key` beside the other certificates of the node. The
  server's certificate is made in memory, for the names, the Service's address and the kubelet's
  `clusterDomain`; Service and Node come from what is stored for the kubelet, so it works offline too.
- The cache's view depends on the client's identity. The kubelet's gets, lists and watches of
  `kube-root-ca.crt` go through the same view at the stored object's resourceVersion [v: test, JSON and protobuf]. What
  is stored stays the apiserver's.
- The node authorizer lets a kubelet only read ConfigMaps [v: `node_authorizer.go`]. `2k8s-kube-api` also
  refuses any write of a ConfigMap that holds the CA, whoever sends it.
- The CA is not limited to the names it is used for: critical name constraints break some TLS libraries [i],
  and whoever has the key was root on the node, over the same pods.

What happens to a pod whose program already runs:

| | |
|---|---|
| Started before the node had this | after the restart of `2k8s-kube-api` the kubelet's watch gets each `kube-root-ca.crt` again [v: test], and the kubelet writes the volume anew at its next sync [v: `RequiresRemount`]. client-go reads the file again since 0.36 [v: `ClientsAllowCARotation`, beta, on]; programs that read it once, as most others do [i], fail with an unknown authority until they restart. In a site they had no endpoint before |
| Converted from KubeEdge | the conversion drains the node and its taint removes the DaemonSets' pods, so every pod starts with the new `ca.crt` [i: S9's design, not run yet] |
| The CA is renewed, after 20 years | same key and name: trust in the old one is good for the new one |
| The CA is replaced by hand | as in the first line |
| On the host's network | kube-proxy's rules hold there too, so in-cluster config works. What must run before kube-proxy uses `https://127.0.0.1:10550` with the CA in `2k8s-kube-api-ca`, as before |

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
