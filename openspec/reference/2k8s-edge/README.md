# 2k8s-edge: replacing KubeEdge — reference

The plan of 2k8s-edge: its requirements, the decisions with their reasons, and the stages. It is not a spec: what is built and
archived is in `openspec/specs/2k8s-edge/`, and each stage below is a change in `openspec/changes/`. What a cluster needs
and how to install is in `docs/`.

Marks: **[v]** checked, with how; **[i]** inferred; **[?]** to check.

## Requirements

| # | Requirement | Where it lands |
|---|---|---|
| R1 | A component on the control plane that edge nodes connect to, through which the core reaches them, and which keeps on each edge Node the status only the core can see | `2k8s-hub` (S1, D13) |
| R2 | Edges may sit behind a firewall or NAT and open the connections to the core themselves; the control plane never reaches them directly | S1 |
| R3 | exec, logs, port-forward (and attach, metrics) | S3 |
| R4 | A caching kube API proxy on the edge | `2k8s-kube-api` (S4) |
| R5 | The edge proxy serves API discovery | S5 |
| R6 | The edge proxy serves JSON and protobuf | S4 |
| R7 | The edge proxy keeps the edge working while disconnected, pods restarting included, for as long as what the node holds is valid (D7) | S7 |
| R8 | The edge proxy supports site-local: a node in a site sees only the endpoints of that site's nodes, a node in none sees all | S6 |
| R9 | containerd as the runtime | S2 (D3) |
| R10 | Up to 1000 edge nodes per cluster, possibly 10 000 | S1, S4, S10 (D8) |
| R11 | `2k8s-hub` is highly available | S1 (D9) |
| R12 | No compatibility with KubeEdge, but a way from it for existing clusters: nodes converted one by one, coexisting with KubeEdge meanwhile | S9 (D11) |
| R13 | Managed through the Kubernetes control plane, without an API of our own; since 2026-12-23 with a script for one node where several steps belong together | S8 (D12) |
| R14 | Run on any conformant Kubernetes cluster: self-managed ones of any distribution (S14, D16), and managed control planes (EKS, GKE, AKS) | S14 (D16), S11 (D14) |
| R15 | An installer or a pipeline can upgrade edge nodes in its own order: each node by one call that can drain it, keeps an operator's cordon and tells the result. Groups and stops are the caller's since 2026-12-23 | S8, S9 |
| R16 | Security: a taken-over edge node gives no more than that node had (one exception: D17) | S1 to S9 (D2, D5, D15) |

## Names

| Name | Runs on | Replaces |
|---|---|---|
| **`2k8s-hub`** | every control plane node, a DaemonSet in `2k8s-edge`, `hostNetwork` | cloudcore |
| **`2k8s-kube-api`** | every edge node, a systemd service | edgecore's edgehub and MetaServer |
| stock `kubelet` + `containerd` | every edge node, systemd | edgecore's edged |

Some names cannot begin with a digit: those of Services, and of nftables tables. There it is `edge-hub`: the Service
`edge-hub-peers`, the tables `edge-hub`; the metrics are `edge_hub_…` and `edge_kube_api_…`.

"Core" is the control plane's nodes, "edge" a node joined through a hub. Capabilities live under
`openspec/specs/2k8s-edge/`.

## Architecture

```
 edge node (behind NAT/firewall)                     core (every control plane node)
 ┌───────────────────────────────┐                   ┌──────────────────────────────────┐
 │ kubelet ─┐                    │                   │        ┌─ peer mesh ─┐            │
 │ pods  ───┤→ 2k8s-kube-api ════╪═ one TLS tunnel ═▶│ ───▶ 2k8s-hub ──TLS──▶ apiserver │
 │          │   cache, filters   │  (edge dials out) │         ▲                        │
 │ kubelet :10450 ◀──────────────╪════ reverse ══════│─────────┘ :10450, any address    │
 │ containerd                    │     streams       │   (nftables rule on the host)    │
 └───────────────────────────────┘                   └──────────────────────────────────┘
```

- **One tunnel per edge, dialled by the edge** (R2): TLS to a hub, streams multiplexed inside
  it. Edge→core streams carry `2k8s-kube-api`'s own TLS connections to kube-apiserver; core→edge
  streams carry kube-apiserver's TLS connections to the kubelet and, where it is turned on, what it sends to pods (D17). 2k8s-hub forwards bytes and sees
  no plaintext API traffic (D2).
- **Every hub active** (R11): a load balancer, if there is one, spreads edges over the hubs; the hubs tell each other which
  tunnels each holds and forward streams to the holder (D9).
- **The kubelet API through one port of all edge kubelets** (R3): what a control plane host dials at that
  port goes to the 2k8s-hub on the same host, which finds the edge node by the address dialled (D4).
- **Caching, discovery, site-local, offline: all in `2k8s-kube-api`** (R4–R8). Each local client's
  requests go upstream with that client's own credentials, so the real apiserver authorizes
  them; the cache answers a client only with what was fetched for the same identity (D5).
- **Stock kubelet and containerd** on the edge (R9, D3).

## Decisions

### D1 — Build our own, not adopt OpenYurt

OpenYurt has the same shape: YurtHub is a caching node proxy with offline reads, the
`servicetopology` (NodePool) and `masterservice` filters, and an on-disk cache; Raven gives an L7
proxy for exec and logs; `yurtadm join` joins kubelet nodes [v: openyurt.io/docs, YurtHub and
yurtadm pages, and the v1.7.0 release notes of 2026-05-06]. Why not adopt it:

- Certified up to Kubernetes 1.34 [v: README]; edge clusters would trail its releases with every upgrade.
- Offline it answers `404` for an object that is not in the cache, takes creates as if done, and has a few fixed discovery
  paths [v: its code, v1.7.0; the root README.md compares more]. R5 and R7 would be our patches, in a fork.
- YurtHub caches only named components by default, and full list/watch from the edge is a known
  bandwidth cost [v: YurtHub FAQ].
- Its join is documented for kubeadm clusters [v: yurtadm page].

Its ideas are used here too: node autonomy, and `kubernetes.default` on the node with a certificate of the cluster (D17).

### D2 — The hub forwards bytes; TLS is end to end

2k8s-hub authenticates the tunnel (the node's kubelet client certificate, or a bootstrap token
before the node has one) and then only splices streams: edge→core streams may only reach the
kube-apiserver endpoint, core→edge streams only the node's own kubelet port and, where it is turned on, its pods (D17). It needs no kube
API rights to proxy, so nothing on the edge acts with a core component's rights — unlike
a proxy that calls the apiserver for its edges. On GKE and AKS the hub also terminates the
kubelet's own TLS and impersonates the node, because those providers give outside nodes no
identity (D14). Its own rights are those of its controllers; `deploy/hub/rbac.yaml` has each with its reason.

Transport: WebSocket over TLS on one port, with yamux streams inside, so an edge behind an
HTTP proxy that allows only `CONNECT` to 443 can still dial (`HTTPS_PROXY` honoured).

The hub listens on 10443. Edges dial what their `HUB_URL` says: a control plane node on that port, or a TCP load balancer in
front of all of them, on 443 where a strict firewall lets nothing else out.

### D3 — Edge backend: stock kubelet + containerd, installed by `join.sh`, no kubeadm

The "backend" is what runs pods on the edge: a kubelet and a CRI runtime. Options:

| Option | For | Against |
|---|---|---|
| **A. stock kubelet + containerd, our script** (chosen) | the upstream kubelet, unchanged; its own TLS bootstrap and certificate rotation are what kubeadm would set up anyway; it needs only flags that kubeadm and k3s have by default, and the CA key at the controller manager (D16) | we write the join (bootstrap token → CSR → kubelet config) |
| B. kubeadm join (as `yurtadm join` does) | known tool, `kubeadm upgrade node`, kubelet config from the cluster | expects a kubeadm-made control plane: `kube-public/cluster-info` signed by the bootstrap signer, `kube-system/kubeadm-config` and `kubelet-config`, which other distributions do not have; its preflight dials the apiserver directly, but ours is only reachable through the tunnel; one more binary whose minor version must match the cluster's |
| C. CRI-O instead of containerd | lean, Kubernetes-only, versioned with Kubernetes | no gain over containerd here; KubeEdge's nodes have containerd already |
| D. k3s agent | kubelet + containerd in one binary | joins only a k3s server |

kubeadm adds nothing the kubelet's own TLS bootstrap does not give, and ties the join to one kind of cluster. That
kube-controller-manager signs the kubelets' requests and the apiserver takes bootstrap tokens: [v: joins in CI on kubeadm, k3s and
MicroK8s].

### D4 — kube-apiserver reaches kubelets by one port of all edge nodes

For all clusters whose control plane hosts we have. Edge nodes keep their real `InternalIP`. All
their kubelets have one port, 10450 by default and never 10250. On each control plane host one static nftables rule
sends what the host dials at that port, at any address, to its own 2k8s-hub, which finds the node by the address. No flag of
the apiserver is needed, one manifest serves all clusters, and TLS runs from end to end.

Not chosen: the egress selector, which needs apiserver flags and puts the hub on the path of all webhooks and aggregated
APIs; and virtual node addresses, which hide the real `InternalIP`.

- **The port.** No distribution uses 10450 and IANA has not assigned it [v: registry, 10444 to 10499]. NodePorts and
  Linux' outgoing ports are above it. The rule runs after kube-proxy's, so Services with this port still work.
- **Two nodes with one address are both refused**; the hub's log, an event and a condition of each name them. Only the first
  `InternalIP` counts, so a node that was taken over can hit one other at a time.
- **An address that moves.** The apiserver may know before the hub's watch does. The hub cannot see whom the apiserver
  wants: there is no name in the TLS handshake with an address, and TLS 1.3 encrypts the kubelet's certificate. So before each new
  connection it writes a mark to its own Node and waits until its watch shows it: all earlier changes are then known. It
  closes open connections whose address went to another node.
- **What is left**, and what an operator can do, is in `docs/requirements.md`: a taken-over node can cut the kubelet API of
  one other, and can get requests on a connection already open until the hub hears of the change.
- **Not built, an option:** a port of its own per node, for clusters whose addresses repeat or that want no trust in reported
  addresses. See M8 in the design.md of `2k8s-edge-managed-planes`.

### D5 — The cache is keyed by identity, and verified offline by signature

Each request goes upstream with the client's credentials: a bearer token as is; the kubelet's
client certificate presented by `2k8s-kube-api`, which reads the kubelet's current certificate on
the same host. Answers are cached per identity, never shared between identities, so no local
authorizer is needed. Offline, a service account token is checked by its signature against the
cluster's JWKS, cached while online, and by `exp` and audience; the pod binding is not checked
offline.

Objects are stored once per identity and request, in protobuf for built-in types and JSON for
custom resources, and encoded on the way out in what the client accepts. On reconnect a watch
resumes from its resourceVersion or, on `410 Gone`, the selection is re-listed and replaced, so a
delete missed while offline leaves nothing behind.

### D6 — Site-local is filtered on the edge, by the endpoint's zone

`2k8s-kube-api` filters EndpointSlices on the way to its clients: an endpoint
stays when its `zone` is this node's site, or it is on this node, or it has neither zone nor node: such
a one is written by hand, often for something outside the cluster. A node in no site sees all endpoints,
as in plain Kubernetes; `edge.2you.io/site-local` turns the filter on or off for a node whatever its site. In a site's nodes
the zone label equals the site label `topology.2you.io/site`: whoever joins the node sets both. The EndpointSlice controller
copies a node's zone into its endpoints [v: its source, Kubernetes v1.34], so no edge watches other Nodes (D8). It does so only when it processes the Service: when a
2k8s-edge node changes its zone, `2k8s-hub` touches the Services concerned (S18). Endpoints objects have no
zone: there only the node's own addresses stay, and those with no node. The cache holds unfiltered objects, so a relabelled node takes effect without a
re-list. `default/kubernetes` is not filtered but replaced (D17).

### D7 — Working offline has no limit of its own

2k8s-edge sets no maximum time offline. What drives the limit is what expires on the node, counted from the loss of the connection:

| What | Lifetime and renewal while online | At least, offline |
|---|---|---|
| Kubelet client certificate | a year (`--cluster-signing-duration` [v: v1.34.2, `signer/config/v1alpha1/defaults.go`]), renewed after 70 to 90% of it [v: client-go `certificate_manager.go`] | 36 days |
| Certificate for `kubernetes.default` on the node (D17) | the same signing duration and renewal; the signer may set another | 36 days |
| Default ServiceAccount token | a year by `exp` [v: `claims.go`], renewed about hourly | a year |
| Token with its own lifetime or audience | its own | its own |
| Serving certificate of `2k8s-kube-api` | ours, for 127.0.0.1 only: 10 years, renewed after 70 to 90% of it | a year |
| Secrets and certificates of applications | theirs, such as 90 days | theirs |

- The kubelet's certificate is the shortest one we do not control. After it expires the node's pods run
  on, but it can only come back with a new bootstrap token. `2k8s-kube-api` could not accept it any longer: the kubelet stops
  presenting it [v: client-go's certificate manager].
- Nothing of ours may be shorter: cached objects, discovery and stored tokens are not dropped by age
  while the tunnel is down.
- Not time, but also a limit: the kubelet removes unused images when the disk fills, a node that was
  away for more than three minor versions needs an upgrade before it may join again, and a clock that
  drifts moves all of these dates.

What it does for that:

- **Tokens:** pods use the default token: the apiserver makes its `exp` a year
  while it reports one hour. Offline, `2k8s-kube-api` answers the kubelet's TokenRequest with the last
  token issued for that pod while it is valid by its own `exp`, so a pod restarted offline mounts it
  (S7).
- **No eviction:** the node lifecycle controller taints an unreachable node and evicts pods that do
  not tolerate it after 300 s. 2k8s-hub adds `unreachable` and
  `not-ready` tolerations without a time limit to pods bound to edge nodes (adding a toleration to a
  running pod is allowed [v: CI]) — OpenYurt's node autonomy. The price: the core cannot tell a dead node
  from a disconnected one, so the pods of a dead one are not started elsewhere until someone deletes
  the node. Where that matters, `autonomySeconds` on the `Site` or the node sets a limit, and a pod can
  opt out.
- **Restart offline, every pod**: `2k8s-kube-api` starts from its disk cache without the tunnel, so the kubelet restarts the
  node's pods after a reboot. A pod on the pod network needs an address for its new sandbox, so the node's CNI must give it
  without a call to the API. The CNI config of the release does, with `ptp` and `host-local` on `Node.spec.podCIDR` [v: CI]; a CNI
  whose IPAM writes to the API for each pod does not. 2k8s-hub gives each node its podCIDR from its `Site`'s range (S8),
  unless kube-controller-manager does.
- **Services follow** the pods that restart offline: the node's clients are shown the addresses that the kubelet could not
  report. Other nodes, also of the same site, learn them only from the core (S7, O4).
- **Writes** are refused offline (`503`), and none is queued, except those of a node's own objects that a preset names: they are kept and delivered later
  ([`local-writes`](../../changes/archive/2026-12-28-2k8s-kube-api-local-writes/), S16). An object that the client knows exists cannot be created again
  (`409`), and with the preset `calico` what Calico notes of a node's and its pods' addresses is answered as if done, for it to start. All Calico cases: [reference](../calico/README.md).
- **Images:** a pod restarted offline needs its image in containerd. One with `imagePullPolicy: Always` cannot restart
  offline: a limit (Q8).

### D8 — Capacity: no per-edge writes, no cluster-wide watches from edges, resume over re-list

At 10 000 edges, anything that scales with edges × something must be small:

| Load | Choice | Rejected |
|---|---|---|
| Tunnel registry | in the hubs' memory, shared over a peer mesh (S1) | a Lease per tunnel: 1000 writes/s at a 10 s renewal |
| Node heartbeats | `nodeLeaseDurationSeconds: 120` (a renewal every 30 s, 333 writes/s), `nodeStatusReportFrequency: 5m`, node-monitor grace 180 s, the cluster's to set (S2) | upstream defaults: 1000 Lease writes/s |
| Site membership | the endpoint's `zone`, no Node watch (S6) | every edge watching all Nodes: each node's status update fanned out to 10 000 edges |
| Reconnect | resume watches from their resourceVersion; re-list only on `410` (S4) | a full re-list per reconnect: a hub restart becomes thousands of lists of all EndpointSlices |
| Herds | jittered reconnect backoff, hub hand-over over 60 s, an APF priority level for edge DaemonSets (S1, S4) | — |
| Kubelet connections | before a new one the hub writes a mark to its own Node (D4); those that come together share it, at most 10 writes/s per hub [?: S10] | reading all Nodes for each connection |

What stays proportional to edges: one upstream watch per identity per selection on each edge
(about 8 identities × 2–4 selections), so 10 000 edges hold some 200 000 watches, and every
EndpointSlice change is sent to every edge before the site filter drops most of it. S10 measures
this; if it is too much, the next step is one watch per node and resource, shared by the clients the
apiserver allows (S12, opt-in by resource), or per-site EndpointSlice mirrors made on core.

Above the edge layer: upstream Kubernetes documents 5000 nodes per cluster as its tested limit
[i: kubernetes.io "Considerations for large clusters", not re-read], and other datastores than etcd are known less.
10 000 edges in one cluster is S10's question, not a promise of this plan.

### D9 — HA: every hub active, no leader

`2k8s-hub` runs on every control plane node; all are active; a load balancer's health check can follow each hub's
readiness. Hubs find each other through the EndpointSlices of a headless Service and keep the
tunnel registry among themselves (D8); a stream for a node held elsewhere goes through the peer
that holds it. Losing a hub costs its edges one reconnect (at most 40 s, and up to 90 s more if its
host is gone without a word); a rolling upgrade hands tunnels over spread across 60 s. Only the
controllers (S8, S7, S9) have a leader: another hub takes them over.

### D10 — CRDs when needed: `Site`

CRDs are used where the data is an API object that people or an installer read and change,
with its own settings or status (D12). They are not used for internal state, or for what a label
or ConfigMap already carries.

| Need | Where it lives | Why |
|---|---|---|
| Site settings and status | **CRD `Site`** (`edge.2you.io/v1alpha1`, cluster-scoped), named as the site label (S8) | autonomy, site-local and the pod CIDR range per site; a per-site summary (nodes, Ready, tunnels) without listing 10 000 Nodes |
| The versions of a node | annotation `edge.2you.io/target-version` on the Node, written by a script for one node (S8) | the node agent does the work and reports on the Node. A CRD `EdgeNodeUpgrade` with groups and progress was built and given up, 2026-12-23: whoever has many nodes has a rolling upgrade already (D12) |
| Site membership | node label `topology.2you.io/site`, with the same value in `topology.kubernetes.io/zone` | the EndpointSlice controller and CNIs read node labels; a CRD would need a controller to copy it there anyway |
| Per-node overrides (autonomy, site-local, cluster DNS, node address) | node labels | one value per node, next to the node |
| Kubelet settings | ConfigMap `2k8s-edge/kubelet-config` | a `KubeletConfiguration` has its own schema; a CRD would wrap it |
| Sums of the binaries | ConfigMap `2k8s-edge/edge-artifacts` | written by whoever releases to the cluster (D15) |
| Tunnel registry | hubs' memory | per-tunnel objects are the writes D8 rules out |
| Edge connected or not | Node Ready, the `Site` status, metrics | per-node status objects are the same write load as Leases |

Edge clients do not read `Site`: 2k8s-hub's controllers do, and turn it into node labels,
annotations and pod tolerations. So it adds nothing to the edge caches (and needs no
protobuf).

### D11 — No KubeEdge compatibility; nodes convert one by one beside KubeEdge

2k8s-edge does not speak KubeEdge's protocols and joins no KubeEdge node. A KubeEdge cluster still gets to 2k8s-edge without
a new cluster (S9):

- **Installing 2k8s-edge changes no node.** 2k8s-hub and its CRD are beside cloudcore.
- **Nodes convert one by one, by a script on the host** (decided 2026-12-23). The
  caller, such as a rolling upgrade, drains the node and takes its DaemonSets' pods off; the script has the host switch; the caller uncordons
  the node once it is Ready on 2k8s-edge under the same name and labels. If that fails, the host runs edgecore again. The script also goes
  back while cloudcore is up.
- **A podCIDR cannot be changed.** Where that of a KubeEdge node is not of the range that 2k8s-hub gives podCIDRs from, the
  caller makes a new Node under the same name, with a new UID.
- **containerd gets the kubelet's cgroup driver** if it has another, and the old one back on a revert.
- **Applications leave the node first.** A conversion restarts containers, so it takes the pods of DaemonSets off too. An
  ordinary upgrade does not restart any, and does this only if asked to.
- **Mixed for as long as needed**, across cluster upgrades:
  - `2k8s-kube-api` listens at `127.0.0.1:10550`, KubeEdge's own address for its edge API, so DaemonSets can keep one pod template;
  - a 2k8s-hub controller keeps NodeGroups and site and zone labels in step both ways. cloudcore
    filters KubeEdge nodes' endpoints by NodeGroup and `2k8s-kube-api` by zone, so both kinds of
    node in a site see the same endpoints [i];
  - exec, logs and metrics of KubeEdge nodes stay on KubeEdge's way; new nodes join as 2k8s-edge.
- **KubeEdge goes when its owner says so.** The hub counts the nodes that still need it, and removes nothing.

KubeEdge supports older Kubernetes versions than 2k8s-edge: see D16.

### D12 — Managed through the Kubernetes control plane, one node by one script

2k8s-edge has no API of its own for operators and no admin endpoint on 2k8s-hub. What it runs is read and changed with the
Kubernetes API (S8). Changed 2026-12-23: 2k8s-edge does not walk over nodes. Where several steps on one node belong together, there is a
script for that node (change `2k8s-edge-node-scripts`).

- **Host access once**, for `join.sh`: the first binaries and a bootstrap token. After that no ssh is needed for the kubelet,
  its config and `2k8s-kube-api`. containerd and the rest of the host stay the owner's.
- **Desired state** in `Site`, ConfigMap `2k8s-edge/kubelet-config`, and labels and the target annotation of the Node (D10).
- **The node agent is `2k8s-kube-api`**: already root under systemd on every edge node, it
  installs the versions and config the cluster names for its node, with digest checks and
  rollback. No extra DaemonSet or binary.
- **Controllers in 2k8s-hub** keep `Site` status, give podCIDRs and add autonomy tolerations. They evict nothing and start no pods, so that a
  taken-over hub cannot.
- **Status** comes from Node conditions (`EdgeSoftwareCurrent`), annotations
  (`edge.2you.io/version`) and CRD status, all readable with kubectl.
- **An upgrade of a node** is a script with kubectl: cordon, drain if asked to, the target, the wait, uncordon. No ssh.
- **A conversion from KubeEdge** (S9) is a script on the host: such a node has no agent of ours yet that could be told.
- **Installers and pipelines** choose the nodes and their order, stop at a failure and report. The price: an upgrade ends with the machine
  that runs it, though a node in the middle finishes or goes back by itself.

### D13 — 2k8s-hub keeps the edge status only the core can see

The kubelet reports a node's own status through the tunnel, as on any node. 2k8s-hub adds what
the kubelet cannot know:

- **The Node condition `EdgeConnected`**: `True` while the node's tunnel is up. When it is down,
  the reason is `Autonomous`, with the time left if the node's autonomy has a limit, or `AutonomyExpired`
  after that. It is written only when the state changes and has held for 30 s, so a hub restart
  does not rewrite 10 000 Nodes (D8). A node that goes back to KubeEdge loses it.
- **The Node condition `EdgeKubeletUnreachable`**: the core cannot dial the node's kubelet, because another node has the same address
  or its kubelet another port (D4).
- **The `Site` status**: counts of nodes, Ready nodes and connected tunnels (S8).

It does not renew a disconnected node's Lease or keep it Ready. That would make the scheduler
place new pods on a node that cannot start them; no eviction comes from tolerations instead (D7).
If S10 shows the kubelets' own Lease writes are too many at 10 000 nodes, the first step is a
longer lease (D8). Having the hub renew Leases for connected nodes would be the next one.

### D14 — Managed control planes: EKS yes, AKS likely, GKE only if a spike passes

On EKS, GKE or AKS the control plane is the provider's. We set no flags there and run nothing on
its hosts. What carries over and what does not (sources in S11's design.md, read 2026-12-20):

| Piece | EKS | GKE | AKS |
|---|---|---|---|
| Tunnel, cache, discovery, site-local, offline, CRDs, APF | unchanged | unchanged | unchanged |
| 2k8s-hub | worker nodes behind an NLB | worker nodes behind a GCP LB | worker nodes behind an Azure LB |
| Kubelet access (D4 needs the control plane's hosts); **not built** | private node address given by the hub, routed by VPC route tables; the control plane reaches the VPC through its ENIs [v: EKS Hybrid Nodes networking] | private address; the control plane reaches nodes over Konnectivity [v: GKE cluster trust]; the route to the hubs [?] | private address; the path [?] |
| Node identity (S2 needs bootstrap tokens and the CSR signer) | Hybrid Nodes: IAM Roles Anywhere, `HYBRID_LINUX` access entry, `system:node:<name>` [v: EKS docs] | none for outside machines [v: not in GKE docs]; from 1.37.2-gke.1606000 new clusters default to control-plane node creation, where "an admission controller rejects any requests from the `kubelet` to create the `Node` object" [v: GKE control-plane-node-creation] → 2k8s-hub impersonates the node, and the Node must be created some other way [?] | flex nodes, public preview since 2026-09-22: on-premises, edge or other regions, joined with managed identity, Azure Arc or a service principal, "over an encrypted overlay network" [v: AKS blog and portal post]; who dials whom, and what the control plane needs to reach [?] |
| Provider deletes Nodes with no VM | no: "there is no CCM for hybrid nodes"; their providerID is `eks-hybrid:///…` [v: EKS hybrid-nodes-concepts-kubernetes] | the gate [?] | flex nodes have none by design [i] |

So:

- **EKS: yes, for on-premises and edge hosts.** It has a documented identity for outside nodes.
  AWS supports Hybrid Nodes only on your own bare metal or VMs: "Running EKS Hybrid Nodes on cloud
  infrastructure, including AWS Regions, AWS Local Zones, AWS Outposts, or in other clouds, is not
  supported" [v: EKS hybrid-nodes-overview]. Edge hosts on EC2 therefore cannot be supported
  Hybrid Nodes (Q10); bare metal and VMs on premises can. Its only network demand, inbound
  10250 from the control plane, is met by a private address the hubs own, not the edge's real one.
- **EKS costs per edge.** Hybrid Nodes are billed per vCPU-hour from join to removal: $0.020 for
  the first 576 000 vCPU-hours a month per region, falling in tiers to $0.006, with nodes over 32
  vCPUs billed as 32. That is about $117 a month for an 8-vCPU edge, and at most about $467 for
  a large one at the first tier [v: aws.amazon.com/eks/pricing and the 2026-11 pricing change
  post].
- **AKS: likely, through flex nodes** (preview). They are AKS's Hybrid Nodes and give edges a
  documented identity. Whether their overlay meets R2 (the node dials out, nothing inbound), or
  whether the private-address path is still needed, is the spike's question.
- **GKE: possible only against the provider.** It has no outside nodes. Newer clusters even
  refuse kubelet-created Nodes, so on top of the impersonating hub (D2 does not hold there), the
  Node must be created another way, and GKE must leave it alone. A spike answers that
  yes or no before any build work.
- **The kubelet path, not built.** Where we have the hosts, D4 is the way. Here a route takes the place of its
  rule: the hub gives each edge node a private address, the kubelet reports it as `InternalIP`, the provider's network
  routes the range to the hubs, and the hub finds the node by the address dialled at the shared port, as in D4. On EKS the
  range must be in RFC 1918 or 100.64.0.0/10 [v: AWS docs, remote node networks].
- **What then shows the private address:** `status.hostIP`, the address of hostNetwork pods and the endpoints made of
  them, NodePorts on `InternalIP` (Q9), and CNIs that detect a node's address by its
  `InternalIP`. The address is on the edge host only as an alias, so other nodes cannot use any of these.
- **The alternative, not built:** the hub's own address as `InternalIP`, and a port per node. It needs no route, but hostNetwork
  pods and `hostIP` then show the hub's host, and Nodes change when a hub goes. S11's design.md compares them.

### D15 — Artefacts come from GHCR and GitHub releases

There is no artefact store of our own.

| Artefact | Where | Named by |
|---|---|---|
| Image `2k8s-hub` | `ghcr.io/2youio/`, public | digest, in the released manifests |
| Manifests, `join.sh` and the scripts for one node; the same for a joining host as a deb and an rpm | GitHub release of `2youio/2k8s-edge` | version |
| `2k8s-kube-api`, amd64 and arm64 | GitHub release of `2youio/2k8s-edge` for its version | version, and SHA-256 from the build |
| `kubelet`, amd64 and arm64 | the upstream binary, unchanged, its signature checked by the release workflow, in a release `kubelet-<version>` of the same repository | the same |
| `containerd` and `runc`, amd64 and arm64, if an upgrade names them | the GitHub releases of `containerd/containerd` and `opencontainers/runc`, no copies | the same |

The workflows are there and have run once. That release candidate was withdrawn; only the kubelet's release is published.

- **Edges download directly, not through the tunnel**: the hub lets edge streams reach only the apiserver (D2). A strict
  firewall must allow `github.com` and `release-assets.githubusercontent.com`, to which its downloads redirect [v: seen on another
  repository's release]. `HTTPS_PROXY` and a mirror (`--releases-url`), which must have all of it, are honoured.
- **The digest comes from the cluster, not from the release.** The cluster's administrator or installer writes the
  build's SHA-256 sums to ConfigMap `2k8s-edge/edge-artifacts`, one key per build (`docs/releases.md`). Whoever can change a release can then stop an
  upgrade, but cannot make a node run another binary.
- **A node that cannot download** keeps its versions and reports why. An upgrade needs GitHub to be
  reachable, running does not.

### D16 — Any conformant cluster, by what it lets us do

2k8s-edge asks a cluster for the Kubernetes API, a place to run the hubs where edges can reach them, and two things that depend on who
runs the control plane:

| Need | Hubs run on the control plane's hosts | Managed: they cannot |
|---|---|---|
| The apiserver reaches kubelets | one port of all edge kubelets, redirected to the hub on the same host (D4) | not built: private node addresses, routed to the hubs by the provider's network (D14, S11) |
| Node identity | bootstrap tokens and the kubelet client signer, which upstream's controller manager has if it is given the cluster's CA key | the provider's, or the hub impersonating the node (D14, S11) |

- The hub checks what it can see of the cluster and says what is missing, in conditions of its Pods; it guesses nothing from the
  distribution's name. The way to the kubelets is the same for all clusters whose hosts we have.
- That flags can be set does not mean that they are. k3s has an egress selector of its own, which must
  be off (`egress-selector-mode: disabled`), and two CAs: the one in `kube-root-ca.crt` does not sign
  kubelet client certificates. MicroK8s needs three more flags: `Node,RBAC`, `NodeRestriction` and
  bootstrap tokens.
- kubeadm's apiserver does not check kubelets' certificates unless `--kubelet-certificate-authority` is
  set. TLS still runs from end to end.
- Paths, ports and flags of a distribution are not in the code. One manifest serves all; the hub finds the
  apiservers in the EndpointSlice `default/kubernetes`.
- Calico is optional: a cluster with another CNI works. The CNI on the edge must give pods addresses offline (D7).
- 2k8s-edge installs with kubectl, from the manifests of a release.
- The Kubernetes minor versions supported and tested are 1.34 to 1.37: the three newest that client-go
  and the images of kind and k3s allow (1.38 is out and follows), and 1.34. Conversions
  from KubeEdge are tested on 1.32, the newest that KubeEdge v1.23.1 supports.

### D17 — The core reaches edge pods for the apiserver only, and edge pods reach the API locally

Decided 2026-12-22 (it answers Q4). Webhooks, aggregated APIs and proxies on edge nodes, and pods with
in-cluster config, are part of what a conformant cluster does.

- The hub carries the **apiserver's** connections to edge pods. It is not a pod network between core and edge. It is off by default, needs no flag of
  the apiserver, and leaves out pods on the host's network. On the control plane's hosts it is a mark, a route and a socket, as kube-proxy has
  translated the connection already and the kernel does that only once.
- `kubernetes.default` on an edge is the node's own `2k8s-kube-api`, with a certificate for the Service's names and
  address that the cluster signs on the node's request, as in OpenYurt. Nothing in a pod's files differs
  from any other node.
- The price, accepted 2026-12-22 as an exception to R16: whoever has taken a node over can be the apiserver to
  pods elsewhere whose traffic they can redirect, until that certificate expires. The first try, a CA made by each node and added
  to `ca.crt`, kept R16 but changed `ca.crt`, which a conformance test compares with the ConfigMap.
- Pods reach it at a link-local address of the host, 169.254.20.11:10550, which is the only endpoint of
  `default/kubernetes` that a node's clients see, in a site or not. It takes connections only from the node's own pods and
  the host, by the Node's podCIDR or the pods' routes, not by anything of a CNI or kube-proxy.

## Stages, in order of work

"Needs" is a hard dependency. S1 came first because everything else rides on the tunnel.

| # | Stage | Requirements | Needs | Change |
|---|---|---|---|---|
| S1 | `2k8s-hub`: tunnel server, authentication, HA peer registry; the edge's end of the tunnel | R1, R2, R10, R11 | — | [`2k8s-hub-tunnel`](../../changes/archive/2026-12-23-2k8s-hub-tunnel/) |
| S2 | Edge join: stock kubelet + containerd through `2k8s-kube-api` | R9, R10 | S1 | archived: [`2k8s-edge-join`](../../changes/archive/2026-12-22-2k8s-edge-join/), spec [`node-join`](../../specs/2k8s-edge/node-join/spec.md) |
| S3 | Kubelet API: exec, logs, attach, port-forward, metrics through one port of all edge kubelets | R3 | S2 | [`2k8s-hub-kubelet-access`](../../changes/archive/2026-12-23-2k8s-hub-kubelet-access/) |
| S4 | Caching proxy: get/list/watch from a disk cache per identity, JSON and protobuf | R4, R6, R10 | S2 | [`2k8s-kube-api-cache`](../../changes/archive/2026-12-23-2k8s-kube-api-cache/) |
| S5 | Discovery and OpenAPI from the cache | R5 | S4 | [`2k8s-kube-api-discovery`](../../changes/archive/2026-12-23-2k8s-kube-api-discovery/) |
| S6 | Site-local endpoint filter | R8 | S4 | [`2k8s-kube-api-site-local`](../../changes/archive/2026-12-23-2k8s-kube-api-site-local/) |
| S7 | Disconnected operation: offline tokens, no eviction, offline restart | R7 | S4 | [`2k8s-kube-api-offline`](../../changes/archive/2026-12-23-2k8s-kube-api-offline/) |
| S8 | Node lifecycle: the node agent, the CRD `Site`, kubelet config from a ConfigMap; a script that upgrades one node, for a rolling upgrade to call, with an optional host step of the cluster's owner | R13, R15 | S2 | [`2k8s-edge-node-scripts`](../../changes/archive/2026-12-23-2k8s-edge-node-scripts/), [`2k8s-edge-lifecycle`](../../changes/archive/2026-12-23-2k8s-edge-lifecycle/), [`2k8s-edge-host-software`](../../changes/archive/2026-12-23-2k8s-edge-host-software/) |
| S9 | Upgrade from KubeEdge: 2k8s-edge beside KubeEdge, nodes converted one by one by a script on the host, KubeEdge removed after the last | R12 | S3, S5, S6, S7, S8 | [`2k8s-edge-node-scripts`](../../changes/archive/2026-12-23-2k8s-edge-node-scripts/), [`2k8s-edge-upgrade`](../../changes/archive/2026-12-23-2k8s-edge-upgrade/) |
| S10 | Capacity: simulated edges, 1000 then 10 000 | R10 | S4 (S6, S7 for the full load) | [`2k8s-edge-scale`](../../changes/2k8s-edge-scale/) |
| S11 | Managed control planes, not built: private node addresses for kubelet access; EKS Hybrid Nodes identity; GKE and AKS through an impersonating hub, each after its spike. Also the option of a kubelet port per node | R14 | S2, S3, S7 | [`2k8s-edge-managed-planes`](../../changes/2k8s-edge-managed-planes/) |
| S12 | Optional, not scheduled: opt-in sharing of watches between the clients of a node, for a list of resources | R10 | S4; started only if S10 shows the need | [`2k8s-kube-api-shared-watches`](../../changes/2k8s-kube-api-shared-watches/) |
| S13 | Kubernetes conformance tests on edge nodes: runner, explained exceptions, comparison with core and KubeEdge nodes | R3, R9 | none for the runner; S2, S3, S5, S6 for a run | [`2k8s-edge-conformance`](../../changes/archive/2026-12-23-2k8s-edge-conformance/) |
| S14 | Any conformant cluster: one manifest, kubelet access without apiserver flags, install with kubectl, tests on kubeadm, k3s and MicroK8s | R14 | S2, S3 | archived: [`2k8s-edge-any-cluster`](../../changes/archive/2026-12-22-2k8s-edge-any-cluster/), spec [`any-cluster`](../../specs/2k8s-edge/any-cluster/spec.md) |
| S15 | The apiserver reaches pods on edge nodes; edge pods reach `kubernetes.default` | R3, R14, R16 | S3, S6, S14 | [`2k8s-edge-pod-access`](../../changes/archive/2026-12-23-2k8s-edge-pod-access/) |
| S16 | Writes of a node's own objects kept offline and delivered later, by configured presets; Calico's IPAM is the first | R7 | S7 | [`2k8s-kube-api-local-writes`](../../changes/archive/2026-12-28-2k8s-kube-api-local-writes/) |
| S17 | Edge nodes without podCIDRs, for a CNI that needs none, as Calico's IPAM | R7, R14 | S8, S16 | [`2k8s-hub-no-pod-cidrs`](../../changes/archive/2026-12-29-2k8s-hub-no-pod-cidrs/) |
| S18 | The hub has the zones of endpoints corrected when a node changes its site | R8 | S6, S8 | [`2k8s-hub-endpoint-zones`](../../changes/archive/2026-12-29-2k8s-hub-endpoint-zones/) |
| S19 | More of Kubernetes' own e2e tests, as profiles of the conformance runner | R3, R8, R9 | S13 | [`2k8s-edge-kubernetes-e2e`](../../changes/archive/2027-01-02-2k8s-edge-kubernetes-e2e/) |
| S20 | A runner for apps and the test suites of other projects, which takes each through an outage; podinfo and cert-manager | R7, R14 | S7, S13 | [`2k8s-edge-app-runner`](../../changes/archive/2027-01-02-2k8s-edge-app-runner/) |
| S21 | The API clients for Python, Java, Rust and Go on the edge | R4, R5, R6, R7 | S20 | [`2k8s-edge-client-tests`](../../changes/archive/2027-01-02-2k8s-edge-client-tests/) |
| S22 | The first apps: Argo CD, Prometheus Operator, CloudNativePG, Valkey, RabbitMQ, Mosquitto, Grafana with Loki | R7, R14 | S20 | [`2k8s-edge-first-apps`](../../changes/2k8s-edge-first-apps/) |
| S23 | The other apps that fit GitHub's runners | R7, R14 | S22 | [`2k8s-edge-more-apps`](../../changes/2k8s-edge-more-apps/) |
| S24 | Apps that need real machines: network, storage, virtual machines, large apps | R7, R9, R14 | S22 | [`2k8s-edge-heavy-apps`](../../changes/2k8s-edge-heavy-apps/) |
| S25 | Operators on the core for apps on the edge: which work | R3, R14 | S22 | [`2k8s-edge-split-apps`](../../changes/2k8s-edge-split-apps/) |

S19 to S25 are the tests with other projects' apps; what they run and why is in [the app tests](../app-tests/README.md).

### State

Each change's `tasks.md` says what was seen in the code or in CI. CI run 51157447870 (commit bda2788): kind and k3s with
Kubernetes 1.34 to 1.37, MicroK8s 1.34, an upgrade, sites, the conformance profile `quick`, and a conversion from KubeEdge and back,
all passed.

| Stage | State |
|---|---|
| S2, S14 | built, and verified on clusters; what was not is in their `tasks.md` |
| S1, S3, S4, S5, S6, S7, S8 | built, and used by CI's clusters. |
| S9 | built, in CI: conversions and reverts, a site with nodes of both kinds, a reboot in the middle of a switch |
| S13 | built; the full suite passes on 1.34 and 1.37 but for the listed exceptions, see `docs/conformance.md` |
| S15 | edge pods reach `kubernetes.default`: built, in CI. The apiserver to edge pods: see the change |
| S10, S11 | not started |
| S12 | not scheduled |
| S16 | built, in CI: against a real apiserver at random, and with Calico's IPAM on two edge nodes |
| S17 | built, in CI: with Calico's IPAM, a node that joins without a podCIDR |
| S18 | built, in CI: a node that joins a site and one that goes to another, without a restart of pods |
| S19, S20, S21, S22, S23, S24, S25 | not started |

The first release candidate is 26.12.0-rc1; there is no final release yet.

## Open questions

- **Q1** Answered: the core-side component also keeps node status (D13).
- **Q2** Dropped: S4 was built without a spike of YurtHub (D1).
- **Q3** Answered: the hub listens on 10443; the port that edges dial is part of their `HUB_URL` (D2).
- **Q4** Answered: yes, through the node's own `2k8s-kube-api` (D17, S15).
- **Q5** Answered: no limit by default, one per site or node if wanted (D7).
- **Q6** Answered: pods restart offline, pod network included, with a CNI that needs no API for it (D7).
- **Q7** Answered: GHCR for images, GitHub releases for the edge binaries (D15).
- **Q8** Pods with `imagePullPolicy: Always` cannot restart offline (D7). Is it enough to say so, or should 2k8s-edge offer
  something, such as an admission policy that sets `IfNotPresent` where the image has a digest?
- **Q9** Managed control planes (D14): EKS first as planned? NodePorts are served on the `InternalIP`, which would be the private
  address there: on which address of the node should they be?
- **Q10** Edge hosts on EC2 with an EKS control plane (D14): AWS does not support them as Hybrid
  Nodes. Run them as ordinary EKS nodes, with `2k8s-kube-api` for cache and site-local but the
  provider's join; run them as Hybrid Nodes unsupported, which AWS still bills; or not at all? S11's EKS spike (task 1.1a)
  tries an EC2 host as a Hybrid Node first.
