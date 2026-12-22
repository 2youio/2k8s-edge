# 2k8s-edge: replacing KubeEdge — reference

2k8s-edge replaces KubeEdge (cloudcore, edgecore, MetaServer, cloudstream) in 2k8s clusters. It is
not a spec: what is built is in `openspec/specs/2k8s-edge/`, and each stage below, once started,
is its change in `openspec/changes/`. The changes listed here are drafts, written ahead of their
stages; each is revised when its stage starts.

The plan was written in the 2k8s repository and moved here on 2026-12-22. Paths under `ke/`, `docs/`,
`backend/`, `jenkins/`, `cli/` and `envs/`, and `openspec/specs/{edge-node,site-local,kubeedge-acceptance}`,
`openspec/reference/kube-admin-rights` and `openspec/changes/rollout-cleanups`, are in the 2k8s
repository. So is the work on its installer, Tekton pipelines and provisioning API.

Marks: **[v]** checked, with how; **[i]** inferred; **[?]** to check. Line numbers are of `main`
at 59b4ca82e (2026-12-20).

## Requirements

| # | Requirement | Where it lands |
|---|---|---|
| R1 | Virtual edge: a 2k8s-core component on the 2k8s control plane, keeping the edge nodes' status where needed | `2k8s-hub` (S1, D13) |
| R2 | Edges may sit behind a firewall or NAT and open the connections to 2k8s-core themselves; the control plane never reaches them directly | S1 |
| R3 | exec, logs, port-forward (and attach, metrics) | S3 |
| R4 | A caching kube API proxy on the edge | `2k8s-kube-api` (S4) |
| R5 | The edge proxy serves API discovery | S5 |
| R6 | The edge proxy serves JSON and protobuf | S4 |
| R7 | The edge proxy keeps the edge working while disconnected, pods restarting included, for as long as what the node holds is valid (D7) | S7 |
| R8 | The edge proxy supports site-local: a node in a site sees only the endpoints of that site's nodes | S6 |
| R9 | containerd as the runtime | S2 (D3) |
| R10 | Up to 1000 edge nodes per cluster, possibly 10 000 | S1, S4, S10 (D8) |
| R11 | `2k8s-hub` is highly available | S1 (D9) |
| R12 | No compatibility with KubeEdge, but an upgrade path from it for existing clusters: nodes upgraded one by one, coexisting with KubeEdge meanwhile | S9 (D11) |
| R13 | Managed through the Kubernetes control plane: no extra tools, utilities or APIs | S8 (D12) |
| R14 | Run on any conformant Kubernetes cluster: self-managed ones of any distribution (S14, D16), and managed control planes (EKS, GKE, AKS) | S14 (D16), S11 (D14) |
| R16 | Security: a taken-over edge node gives no more than that node had (one exception: D17) | S1 to S9 (D2, D5, D15) |
| R15 | Edge upgrades keep the rolling 2k8s upgrade's behaviour and API (`edge-node/node-upgrade`, the cluster's `upgrade` settings, pool and host upgrades, results by host); some of it may be a change on the 2k8s side | S8, S9 |

"Virtual edge" is the core-side half of the edge (cloudcore's place): the component on the control
plane that edges connect to, through which the control plane reaches them, and which keeps on
each edge Node the status only the core can see (Q1, answered 2026-12-20).

## Names

| Name | Runs on | Replaces |
|---|---|---|
| **`2k8s-hub`** | every core node, a DaemonSet in `2k8s-edge`, `hostNetwork` | cloudcore (cloudhub, cloudstream, the tunnel's iptables-manager DNAT) |
| **`2k8s-kube-api`** | every edge node, a systemd service | edgecore's edgehub and MetaServer |
| stock `kubelet` + `containerd` | every edge node, systemd | edgecore's edged (kubelet v1.31 embedded) |

Capabilities live under `openspec/specs/2k8s-edge/`.

## Today (what is replaced)

From a survey of `main`; file:line refs are where each was read [v: read].

- The fork `2youio/kubeedge` v1.22.1, build `v1.22.1-49-2youio64` (`ke/install/kubeedge-fork.sh:3-7`).
  cloudcore is installed by keadm, one replica on a core node, `hostNetwork`
  (`2k8s-core-install-tekton.sh:3234-3335`), behind the cluster NLB on 10000-10004.
- Edge nodes run edgecore with edged (an embedded kubelet), containerd, MetaServer on
  `127.0.0.1:10550`, `edgeStream` on (`2k8s-edge-node-install.sh:2328-2376, 2596-2640`).
- Pods on edge (calico-node-edge, coredns-edge, kube-proxy-edge-nftables, alloy-edge, edge
  Prometheus, gobgp, meta-v2-ghost-check) read the API through MetaServer with 48-hour tokens
  (`openspec/specs/edge-node/offline-tokens`).
- Site-local endpoint filtering is done in cloudcore by the fork's `range-nodegroup` topology
  (`ke/site-cluster/endpoint-filtering/README.md`), by NodeGroup membership.
- KubeEdge CRDs in use outside cloudcore: only `NodeGroup` (`apps.kubeedge.io`), for site
  membership and `edge-zone.sh`; `ServiceAccountAccess` and `ObjectSync` are cloudcore's own
  bookkeeping, read only by the ghost check and the acceptance suite [v: grep of `ke`, `backend`,
  `jenkins`, `cli` for `*.kubeedge.io`].
- exec and logs go apiserver → node's advertised kubelet port → DNAT on core nodes
  (`cloud-iptables-manager`) → cloudstream :10003 → edgestream websocket the edge opened to :10004
  (`ke/metrics-server/README.md:7-37`). metrics-server rides the same path with
  `--kubelet-insecure-tls`. port-forward is not used or tested today.
- Known defects that shape this plan: ghost rows in `meta_v2` (KEDEV-535, KEDEV-770), empty-UID
  rows after failed forwarded writes, no API discovery in MetaServer before fork build 64 (upstream 1.23),
  protobuf bodies only from fork build 45, MetaServer not starting offline (KEDEV-1080), Calico
  IPAM writes needing the cloud (KEDEV-875), cloudcore's broad rights acting for MetaServer
  writes (`kube-admin-rights/findings.md`), one cloudcore replica.
- The acceptance suite (`openspec/specs/kubeedge-acceptance`, `ke/tests/acceptance`) checks
  invariants INV-1…INV-12 under disruptions D1–D8; its longest outage is minutes, not 24 hours.

## Architecture

```
 edge node (behind NAT/firewall)                     core (MicroK8s on EC2, every core node)
 ┌───────────────────────────────┐                   ┌──────────────────────────────────┐
 │ kubelet ─┐                    │                   │        ┌─ peer mesh ─┐            │
 │ pods  ───┤→ 2k8s-kube-api ════╪═ one TLS tunnel ═▶│ NLB → 2k8s-hub ──TLS──▶ apiserver │
 │          │   cache, filters   │  (edge dials out) │         ▲                        │
 │ kubelet :10450 ◀──────────────╪════ reverse ══════│─────────┘ :10450, any address    │
 │ containerd                    │     streams       │   (nftables rule on the host)    │
 └───────────────────────────────┘                   └──────────────────────────────────┘
```

- **One tunnel per edge, dialled by the edge** (R2): TLS to the NLB, streams multiplexed inside
  it. Edge→core streams carry `2k8s-kube-api`'s own TLS connections to kube-apiserver; core→edge
  streams carry kube-apiserver's TLS connections to the kubelet and, where it is turned on, what it sends to pods (D17). 2k8s-hub forwards bytes and sees
  no plaintext API traffic (D2).
- **Every hub active** (R11): the NLB spreads edges over the hubs; the hubs tell each other which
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

- Certified up to Kubernetes 1.34 [v: README]; we would trail its releases for every MicroK8s
  upgrade, the problem we have with the KubeEdge fork today.
- Its docs do not state protobuf support, discovery from cache, or how service account tokens
  work offline [v: not found in the YurtHub page and FAQ]; R5–R7 would be our patches again, in a
  second fork.
- YurtHub caches only named components by default, and full list/watch from the edge is a known
  bandwidth cost [v: YurtHub FAQ].
- Its join is documented for kubeadm clusters; MicroK8s is not mentioned [v: yurtadm page].

Reuse its ideas (masterservice rewrite, per-component cache, node autonomy) and, where it is
Apache-2.0 code we can vendor cleanly, its filters. Q2 asks for a one-week spike of YurtHub
against a MicroK8s core before S4, to price R5–R7 on top of it.

### D2 — The hub forwards bytes; TLS is end to end

2k8s-hub authenticates the tunnel (the node's kubelet client certificate, or a bootstrap token
before the node has one) and then only splices streams: edge→core streams may only reach the
kube-apiserver endpoint, core→edge streams only the node's own kubelet port and, where it is turned on, its pods (D17). It needs no kube
API rights to proxy, so nothing on the edge acts with a core component's rights — unlike
MetaServer writes made as cloudcore today. On GKE and AKS the hub also terminates the
kubelet's own TLS and impersonates the node, because those providers give outside nodes no
identity (D14). Its own rights are listed per stage: `tokenreviews`
(S1), reading Nodes (S1, S3), the Node condition `EdgeConnected` (S1, D13), approving edge serving CSRs (S2), patching pod
tolerations (S7), cordon, drain, Node annotations, `spec.podCIDR` and the two CRDs (S8).

Transport: WebSocket over TLS on one NLB port, with yamux streams inside, so an edge behind an
HTTP proxy that allows only `CONNECT` to 443 can still dial (`HTTPS_PROXY` honoured).

The hub always listens on 10443. The NLB listener that edges dial is 443 by default, which passes
strict firewalls, and 10443 where 443 is needed for something else. A standalone cluster has no NLB:
its edges dial the core node on 10443. The setting belongs to the cluster; changing it on a cluster
with edge nodes needs both listeners until every node uses the new one.

### D3 — Edge backend: stock kubelet + containerd, installed by our installer, no kubeadm

The "backend" is what runs pods on the edge: a kubelet and a CRI runtime. Options:

| Option | For | Against |
|---|---|---|
| **A. stock kubelet + containerd, our installer** (chosen) | the same kubelet as core's MicroK8s version; containerd is already on every edge node [v: `--remote-runtime-endpoint=unix:///run/containerd/containerd.sock`, `ke/site-cluster/kube-proxy/README.md:41-44`]; the installer already owns node setup, upgrades and the firewall; kubelet's TLS bootstrap and certificate rotation are what kubeadm would set up anyway | we write the join (bootstrap token → CSR → kubelet config), about what `keadm join` wrapping does today |
| B. kubeadm join (as `yurtadm join` does) | known tool, `kubeadm upgrade node`, kubelet config from the cluster | expects a kubeadm-made control plane: `kube-public/cluster-info` signed by the bootstrap signer, `kube-system/kubeadm-config` and `kubelet-config`, the bootstrap-token RBAC; MicroK8s makes none of these [?: list on core-dev], so we would fake them and keep them in step with MicroK8s; its preflight dials the apiserver directly, but ours is only reachable through the tunnel, so it runs against `2k8s-kube-api`, which must be up first; one more binary whose minor version must match the cluster's |
| C. CRI-O instead of containerd | lean, Kubernetes-only, versioned with Kubernetes | no gain over containerd here; nerdctl old nodes, our images and runbooks assume containerd |
| D. k3s agent | kubelet + containerd in one binary | joins only a k3s server |

kubeadm adds nothing kubelet's own TLS bootstrap does not give, and costs a fake kubeadm control
plane. Revisit if MicroK8s is ever replaced by a kubeadm control plane. Whether MicroK8s's
kube-controller-manager signs kubelet client CSRs and its apiserver accepts bootstrap tokens is
the first task of S2 [?].

### D4 — kube-apiserver reaches kubelets by one port of all edge nodes

Decided 2026-12-22, for all clusters whose control plane hosts we have. Edge nodes keep their real `InternalIP`. All
their kubelets have one port, 10450 by default and never 10250. On each control plane host one static nftables rule
sends what the host dials at that port, at any address, to its own 2k8s-hub, which finds the node by the address. No flag of
the apiserver is needed, one manifest serves all clusters, and TLS runs from end to end.

It replaces two ways that had been built: the egress selector, which needs apiserver flags and puts the hub on the
path of all webhooks and aggregated APIs, and virtual node addresses, which hide the real `InternalIP`.

- **The port.** No distribution uses 10450 and IANA has not assigned it [v: registry, 10444 to 10499]. NodePorts and
  Linux' outgoing ports are above it. The rule runs after kube-proxy's, so Services with this port still work.
- **Two nodes with one address are both refused**, with an error, an event and a condition that name them. Only the first
  `InternalIP` counts, so a node that was taken over can hit one other at a time.
- **An address that moves.** The apiserver may know before the hub's watch does. The hub cannot see whom the apiserver
  wants: there is no name in the TLS handshake with an address, and TLS 1.3 encrypts the kubelet's certificate. So before each new
  connection it writes a mark to its own Node and waits until its watch shows it: all earlier changes are then known. It
  closes open connections whose address went to another node.
- **What is left**, and what an operator can do, is in `docs/requirements.md`: a taken-over node can cut the kubelet API of
  one other, and can get requests on a connection already open until the hub hears of the change.
- **Not built, an option:** a port of its own per node, for clusters whose addresses repeat or that want no trust in reported
  addresses. See the design.md of `2k8s-edge-any-cluster`.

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
delete missed while offline leaves nothing behind (the `meta_v2` ghost class).

### D6 — Site-local is filtered on the edge, by the endpoint's zone

`2k8s-kube-api` filters EndpointSlices (and Endpoints) on the way to its clients: an endpoint
stays when its `zone` is this node's site, or it is on this node. A node in no site sees all endpoints,
as in plain Kubernetes (decided 2026-12-22; `range-nodegroup` leaves it only its own [v:
endpoint-filtering README:61-85], which `edge.2you.io/site-local=true` still gives). On edge
nodes the zone label equals the site label `topology.2you.io/site` (already the per-site Calico
pool selector [v: `openspec/specs/site-local/cluster-install`]); the EndpointSlice controller
copies a node's zone into its endpoints [i], so no edge watches other Nodes (D8). The cache holds
unfiltered objects, so a relabelled node takes effect without a re-list.

### D7 — Working offline needs three things beyond the cache, and has no limit of its own

2k8s-edge sets no maximum time offline (decided 2026-12-22; it was 24 hours). What drives the limit is
what expires on the node, counted from the loss of the connection:

| What | Lifetime and renewal while online | At least, offline |
|---|---|---|
| Kubelet client certificate | a year (`--cluster-signing-duration` [v: v1.34.2, `signer/config/v1alpha1/defaults.go`]), renewed after 70 to 90% of it [v: client-go `certificate_manager.go`] | 36 days |
| Certificate for `kubernetes.default` on the node (D17) | the same signing duration and renewal; the signer may set another | 36 days |
| Default ServiceAccount token | a year by `exp` [v: `claims.go`], renewed about hourly | a year |
| Token with its own lifetime or audience | its own | its own |
| Serving certificate of `2k8s-kube-api` | ours, for 127.0.0.1 only: 10 years, renewed after 70 to 90% of it | a year |
| Secrets and certificates of applications | theirs, such as 90 days | theirs |

- The kubelet's certificate is the shortest one we do not control. After it expires the node's pods run
  on, but it can only come back with a new bootstrap token. Whether `2k8s-kube-api` can still accept it
  locally, so that offline work goes on past that date, is S7's to find out [?].
- Nothing of ours may be shorter: cached objects, discovery and stored tokens are not dropped by age
  while the tunnel is down.
- Not time, but also a limit: the kubelet removes unused images when the disk fills, a node that was
  away for more than three minor versions needs an upgrade before it may join again, and a clock that
  drifts moves all of these dates.


- **Tokens:** pods use the default token (decided 2026-12-22): the apiserver makes its `exp` a year
  while it reports one hour. Offline, `2k8s-kube-api` answers the kubelet's TokenRequest with the last
  token issued for that pod while it is valid by its own `exp`, so a pod restarted offline mounts it
  (S7). The 48-hour token volumes of the platform pods work here too, but are not needed. They stay in
  the pod templates, which both kinds of node share, until the last KubeEdge node is converted (S9):
  KubeEdge drops a cached token after the reported hour [v: `RunExpiredTokenGC` in
  `edge/pkg/metamanager/client/serviceaccount.go` at `2youio64`], so there they are needed offline.
- **No eviction:** the node lifecycle controller taints an unreachable node and evicts pods that do
  not tolerate it after 300 s; no 2k8s component adds tolerations today [v: grep of
  `ke/2k8s-pod-webhook/src` and `ke/install` for `tolerationSeconds`/`unreachable`]. Whether
  edge pods are evicted today during a long outage [?]. 2k8s-hub adds `unreachable` and
  `not-ready` tolerations without a time limit to pods bound to edge nodes (adding a toleration to a
  running pod is allowed [i]) — OpenYurt's node autonomy. The price: the core cannot tell a dead node
  from a disconnected one, so the pods of a dead one are not started elsewhere until someone deletes
  the node. Where that matters, `autonomySeconds` on the `Site` or the node sets a limit, and a pod can
  opt out.
- **Restart offline, every pod** (Q6, answered 2026-12-20): `2k8s-kube-api` starts from its disk
  cache without the tunnel, so the kubelet restarts the node's pods after a reboot (the gap
  KEDEV-1080 leaves today). A pod on the pod network needs an address for its new sandbox, and
  Calico IPAM writes to the API for each one, so it fails offline [v: `ke/site-cluster/PROGRESS-AGAINST-DESIGN.md:133-145`,
  measured once]. 2k8s-edge nodes therefore use `host-local` IPAM on `Node.spec.podCIDR`. That is
  what the edge used before KEDEV-875, which gave it up on 2026-11-05 for a simpler setup [v: same
  lines]. 2k8s-hub gives each node its podCIDR from its `Site`'s range, so the per-site ranges of
  today's per-site pools stay (S7, S8). Calico must still route those ranges over VXLAN
  [?: `USE_POD_CIDR` with VXLAN, S7's first task]. Writes are still refused offline (`503`), with
  one listed exception: the pod IP annotation Calico's CNI patches, if CNI ADD fails without it
  [?: S7 task 1.3].
- **Images:** a pod restarted offline needs its image in containerd. Platform pods pin images
  with `IfNotPresent`. A tenant pod with `imagePullPolicy: Always` cannot restart offline: it is
  listed as a limit, and the pod webhook may set `IfNotPresent` on pods with a digest [?: Q8].

### D8 — Capacity: no per-edge writes, no cluster-wide watches from edges, resume over re-list

At 10 000 edges, anything that scales with edges × something must be small:

| Load | Choice | Rejected |
|---|---|---|
| Tunnel registry | in the hubs' memory, shared over a peer mesh (S1) | a Lease per tunnel: 1000 writes/s on k8s-dqlite at a 10 s renewal |
| Node heartbeats | `nodeLeaseDurationSeconds: 120` (a renewal every 30 s, 333 writes/s), `nodeStatusReportFrequency: 5m`, node-monitor grace 180 s (S2) | upstream defaults: 1000 Lease writes/s |
| Site membership | the endpoint's `zone`, no Node watch (S6) | every edge watching all Nodes: each node's status update fanned out to 10 000 edges |
| Reconnect | resume watches from their resourceVersion; re-list only on `410` (S4) | a full re-list per reconnect: a hub restart becomes thousands of lists of all EndpointSlices |
| Herds | jittered reconnect backoff, hub hand-over over 60 s, an APF priority level for edge DaemonSets (S1, S4) | — |

What stays proportional to edges: one upstream watch per identity per selection on each edge
(about 8 identities × 2–4 selections), so 10 000 edges hold some 200 000 watches, and every
EndpointSlice change is sent to every edge before the site filter drops most of it. S10 measures
this; if it is too much, the next step is one watch per node and resource, shared by the clients the
apiserver allows (S12, opt-in by resource), or per-site EndpointSlice mirrors made on core.

Above the edge layer: upstream Kubernetes documents 5000 nodes per cluster as its tested limit
[i: kubernetes.io "Considerations for large clusters", not re-read], and k8s-dqlite at that size
is untested by us (its watch issues: `k8s-dqlite-watch-fix-upstream`). 10 000 edges in one cluster
is S10's question, not a promise of this plan; the answer may be etcd, or several clusters per
tenant.

### D9 — HA: every hub active, no leader

`2k8s-hub` runs on every core node; all are active; the NLB health check follows each hub's
readiness. Hubs find each other through the EndpointSlices of a headless Service and keep the
tunnel registry among themselves (D8); a stream for a node held elsewhere goes through the peer
that holds it. Losing a hub costs its edges one reconnect (at most 40 s); a rolling upgrade hands
tunnels over spread across 60 s. No component of 2k8s-edge on core has a single replica, unlike
cloudcore today.

### D10 — CRDs when needed: `Site` and `EdgeNodeUpgrade`

CRDs are used where the data is an API object people or the provisioning API read and change,
with its own settings or status (D12). They are not used for internal state, or for what a label
or ConfigMap already carries.

| Need | Where it lives | Why |
|---|---|---|
| Site settings and status | **CRD `Site`** (`edge.2you.io/v1alpha1`, cluster-scoped), named as the site label (S8) | autonomy, site-local and the pod CIDR range per site; a per-site summary (nodes, Ready, tunnels) without listing 10 000 Nodes |
| Edge software upgrades | **CRD `EdgeNodeUpgrade`** (S8) | versions, groups, drain and progress as one object the provisioning API applies and reads |
| Site membership | node label `topology.2you.io/site`, mirrored to `topology.kubernetes.io/zone` | Calico pools and the EndpointSlice controller read node labels; a CRD would need a controller to copy it there anyway |
| Per-node overrides (autonomy) | node labels | one value per node, next to the node |
| Kubelet settings | ConfigMap `2k8s-edge/kubelet-config` | a `KubeletConfiguration` has its own schema; a CRD would wrap it |
| Tunnel registry | hubs' memory | per-tunnel objects are the writes D8 rules out |
| Edge connected or not | Node Ready, the `Site` status, metrics | per-node status objects are the same write load as Leases |

Edge clients do not read these CRDs: 2k8s-hub's controllers do, and turn them into node labels,
annotations and pod tolerations. So the CRDs add nothing to the edge caches (and need no
protobuf). KubeEdge's NodeGroup goes away in S9 (D11).

### D11 — No KubeEdge compatibility; nodes convert one by one beside KubeEdge

2k8s-edge does not speak KubeEdge's protocols, does not read its CRDs, and joins no KubeEdge
node. A KubeEdge cluster still gets to 2k8s-edge without a new cluster (S9):

- **The cluster upgrade only adds 2k8s-edge.** 2k8s-hub and the CRDs are
  installed beside cloudcore, and no node changes.
- **Nodes convert one by one, on request.** An `EdgeNodeUpgrade` in conversion mode names one node,
  a list or a selector. Each node is drained, switched by a Job pinned to it (no ssh, D12), and
  uncordoned once Ready on 2k8s-edge under the same name and labels. It can be reverted while
  cloudcore is up.
- **Mixed for as long as needed**: days or weeks, across later cluster upgrades. While any
  KubeEdge node remains, the following hold:
  - every build keeps cloudcore, iptables-manager, the KubeEdge installer paths and NLB ports
    10000-10004;
  - `2k8s-kube-api` listens where MetaServer did (`127.0.0.1:10550`), so the edge DaemonSets keep
    one pod template; the exception is Calico. `calico-node-edge` on KubeEdge nodes keeps Calico
    IPAM, and a second DaemonSet on 2k8s-edge nodes uses `host-local` (D7). A site's KubeEdge pool
    and its 2k8s-edge range do not overlap;
  - a 2k8s-hub controller keeps NodeGroups and site and zone labels in step both ways. cloudcore
    filters KubeEdge nodes' endpoints by NodeGroup and `2k8s-kube-api` by zone, so both kinds of
    node in a site see the same endpoints;
  - exec, logs and metrics reach KubeEdge nodes through 2k8s-hub's direct dial to the existing
    DNAT (S3);
  - KubeEdge nodes keep today's node upgrade; new nodes join as 2k8s-edge.
- **KubeEdge goes after its last node.** The first install or upgrade with no KubeEdge node removes
  it from the cluster. Dropping it from the build is a rollout-cleanups task, gated on no KubeEdge
  node on any cluster.

The cost is two edge stacks in every build and on the core for the length of the migration, and
one seam to test: a site with both kinds of node (S9's mixed-site scenario).

### D12 — Managed through the Kubernetes control plane only

2k8s-edge has no tool, utility or API of its own for operators: no keadm, no node CLI, no admin
endpoint on 2k8s-hub. Everything is read and changed with the Kubernetes API (S8):

- **Host access once**, for the bootstrap: containerd, the first binaries, a 1-hour bootstrap
  token. After that no ssh and no installer rerun on an edge node. This extends
  `edge-node/kubectl-managed`.
- **Desired state** in `EdgeNodeUpgrade`, `Site`, ConfigMap `2k8s-edge/kubelet-config` and node
  labels (D10).
- **The node agent is `2k8s-kube-api`**: already root under systemd on every edge node, it
  installs the versions and config the cluster names for its node, with digest checks and
  rollback. No extra DaemonSet or binary.
- **Controllers in 2k8s-hub** walk upgrades (cordon, drain, target version, uncordon), keep
  `Site` status, and add autonomy tolerations.
- **Status** comes from Node conditions (`EdgeSoftwareCurrent`), annotations
  (`edge.2you.io/version`) and CRD status, all readable with kubectl.
- **The KubeEdge upgrade** (S9) converts nodes the same way, one by one through an
  `EdgeNodeUpgrade`, with a privileged Job per node instead of ssh.

The provisioning API, Tekton and Jenkins stop running edge-node scripts over ssh for upgrades
and settings. They apply these objects and read their status.

### D13 — 2k8s-hub keeps the edge status only the core can see

The kubelet reports a node's own status through the tunnel, as on any node. 2k8s-hub adds what
the kubelet cannot know:

- **The Node condition `EdgeConnected`**: `True` while the node's tunnel is up. When it is down,
  the reason is `Autonomous`, with the time left if the node's autonomy has a limit, or `AutonomyExpired`
  after that. It is written only when the state changes and has held for 30 s, so a hub restart
  does not rewrite 10 000 Nodes (D8).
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
  supported" [v: EKS hybrid-nodes-overview]. Our EC2 edge hosts therefore cannot be supported
  Hybrid Nodes (Q10); bare metal and OpenShift VMs on premises can. Its only network demand, inbound
  10250 from the control plane, is met by a private address the hubs own, not the edge's real one.
- **EKS costs per edge.** Hybrid Nodes are billed per vCPU-hour from join to removal: $0.020 for
  the first 576 000 vCPU-hours a month per region, falling in tiers to $0.006, with nodes over 32
  vCPUs billed as 32. That is about $117 a month for an 8-vCPU edge, and at most about $467 for
  a large one at the first tier [v: aws.amazon.com/eks/pricing and the 2026-11 pricing change
  post]. A MicroK8s core has no per-edge fee. A cluster of 1000 8-vCPU edges would be about 5.8
  million vCPU-hours a month, so at most about $85 000 a month [i: the bounds of the middle tiers
  not read].
- **AKS: likely, through flex nodes** (preview). They are AKS's Hybrid Nodes and give edges a
  documented identity. Whether their overlay meets R2 (the node dials out, nothing inbound), or
  whether the private-address path is still needed, is the spike's question.
- **GKE: possible only against the provider.** It has no outside nodes. Newer clusters even
  refuse kubelet-created Nodes, so on top of the impersonating hub (D2 does not hold there), the
  Node must be created another way, and GKE must leave it alone. A 24-hour spike answers that
  yes or no before any build work.
- **The kubelet path, not built.** Where we have the hosts, D4 is the way. Here a route takes the place of its
  rule: the hub gives each edge node a private address, the kubelet reports it as `InternalIP`, the provider's network
  routes the range to the hubs, and the hub finds the node by the address dialled at the shared port, as in D4. On EKS the
  range must be in RFC 1918 or 100.64.0.0/10 [v: AWS docs, remote node networks], so 198.18.0.0/16 cannot be used.
- **What then shows the private address:** `status.hostIP`, the address of hostNetwork pods and the endpoints made of
  them, NodePorts on `InternalIP` (`site-local/nodeport-addresses`, Q9), and CNIs that detect a node's address by its
  `InternalIP`. The address is on the edge host only as an alias, so other nodes cannot use any of these.
- **The alternative, not built:** the hub's own address as `InternalIP`, and a port per node. It needs no route, but hostNetwork
  pods and `hostIP` then show the hub's host, and Nodes change when a hub goes. S11's design.md compares them.

### D15 — Artefacts come from GHCR and GitHub releases

Decided 2026-12-22 (it answers Q7). There is no artefact store of our own.

| Artefact | Where | Named by |
|---|---|---|
| Images: `2k8s-hub` | `ghcr.io/2youio/2k8s-hub`, public | digest, in the DaemonSet |
| `2k8s-kube-api`, amd64 and arm64 | GitHub release of `2youio/2k8s-edge` for its version | version, and SHA-256 from the build |
| `kubelet`, amd64 and arm64 | the upstream binary, unchanged, in a release `kubelet-<version>` of the same repository | the same |

- **Edges download directly, not through the tunnel.** They already pull images from `ghcr.io`
  directly [v: `docs/ghcr.md`], and the hub lets edge streams reach only the apiserver (D2). GitHub is
  a second host to allow in a strict firewall, with `release-assets.githubusercontent.com`, to which its
  downloads redirect [v: seen on another repository's release]. `HTTPS_PROXY` is honoured.
- **The digest comes from the cluster, not from the release.** The core install writes the build's
  SHA-256 sums to ConfigMap `2k8s-edge/edge-artifacts`, one key per build (`docs/releases.md`). Whoever can change a release can then stop an
  upgrade, but cannot make a node run another binary.
- **A node that cannot download** keeps its versions and reports why. An upgrade needs GitHub to be
  reachable, running does not.

### D16 — Any conformant cluster, by what it lets us do

Decided 2026-12-22. MicroK8s is the first core, not a condition. 2k8s-edge asks a cluster for the
Kubernetes API, a place to run the hubs where edges can reach them, and two things that depend on who
runs the control plane:

| Need | Hubs run on the control plane's hosts | Managed: they cannot |
|---|---|---|
| The apiserver reaches kubelets | one port of all edge kubelets, redirected to the hub on the same host (D4) | not built: private node addresses, routed to the hubs by the provider's network (D14, S11) |
| Node identity | bootstrap tokens and the kubelet client signer, which upstream's controller manager has if it is given the cluster's CA key | the provider's, or the hub impersonating the node (D14, S11) |

- What a cluster offers is a setting, checked at the start with a clear error, not guessed from its
  name. The way to the kubelets is the same for all clusters whose hosts we have.
- That flags can be set does not mean that they are. k3s has an egress selector of its own, which must
  be off (`egress-selector-mode: disabled`), and two CAs: the one in `kube-root-ca.crt` does not sign
  kubelet client certificates. MicroK8s needs three more flags: `Node,RBAC`, `NodeRestriction` and
  bootstrap tokens.
- kubeadm's apiserver does not check kubelets' certificates unless `--kubelet-certificate-authority` is
  set. TLS still runs from end to end.
- Paths, ports and flags of a distribution are not in the code. One manifest serves all; the hub finds the
  apiservers in the EndpointSlice `default/kubernetes`.
- Calico, and anything else that 2k8s brings, is optional: a cluster with another CNI works, with the
  CNI's own way to give edge pods addresses offline.
- 2k8s-edge installs without 2k8s, from the manifests of a release.
- The Kubernetes minor versions supported and tested are 1.34 to 1.37: the three newest that client-go
  and the images of kind and k3s allow (1.38 is out and follows), and 1.34. A cluster with KubeEdge nodes,
  whose kubelet is 1.31, cannot go past 1.34 before they are converted.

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

"Needs" is a hard dependency. S1 is 2k8s-core first: the tunnel and the kubelet path are
the riskiest unknowns (D4), everything else rides on them, and they can be tested with a
pass-through edge client before any node joins.

| # | Stage | Requirements | Needs | Change |
|---|---|---|---|---|
| S1 | `2k8s-hub`: tunnel server, authentication, HA peer registry, NLB listener; `2k8s-kube-api` in pass-through mode | R1, R2, R10, R11 | — | [`2k8s-hub-tunnel`](../../changes/2k8s-hub-tunnel/) |
| S2 | Edge join: stock kubelet + containerd through `2k8s-kube-api` | R9, R10 | S1 | [`2k8s-edge-join`](../../changes/2k8s-edge-join/) |
| S3 | Kubelet API: exec, logs, attach, port-forward, metrics through one port of all edge kubelets | R3 | S2 | [`2k8s-hub-kubelet-access`](../../changes/2k8s-hub-kubelet-access/) |
| S4 | Caching proxy: get/list/watch from a disk cache per identity, JSON and protobuf | R4, R6, R10 | S2 | [`2k8s-kube-api-cache`](../../changes/2k8s-kube-api-cache/) |
| S5 | Discovery and OpenAPI from the cache | R5 | S4 | [`2k8s-kube-api-discovery`](../../changes/2k8s-kube-api-discovery/) |
| S6 | Site-local endpoint filter | R8 | S4 | [`2k8s-kube-api-site-local`](../../changes/2k8s-kube-api-site-local/) |
| S7 | Disconnected operation: offline tokens, no eviction, offline restart | R7 | S4 | [`2k8s-kube-api-offline`](../../changes/2k8s-kube-api-offline/) |
| S8 | Node lifecycle through the API: `EdgeNodeUpgrade` and `Site` CRDs, the node agent, kubelet config from a ConfigMap; the rolling 2k8s upgrade drives `EdgeNodeUpgrade`; an optional host step of the cluster's owner on each node | R13, R15 | S2 (S9 for the host step) | [`2k8s-edge-lifecycle`](../../changes/2k8s-edge-lifecycle/), [`2k8s-edge-host-step`](../../changes/2k8s-edge-host-step/) |
| S9 | Upgrade from KubeEdge: 2k8s-edge beside KubeEdge, nodes converted one by one through the API, KubeEdge removed after the last | R12 | S3, S5, S6, S7, S8 | [`2k8s-edge-upgrade`](../../changes/2k8s-edge-upgrade/) |
| S10 | Capacity: simulated edges, 1000 then 10 000 | R10 | S4 (S6, S7 for the full load) | [`2k8s-edge-scale`](../../changes/2k8s-edge-scale/) |
| S11 | Managed control planes: private node addresses for kubelet access; EKS Hybrid Nodes identity; GKE and AKS through an impersonating hub, each after its spike | R14 | S2, S3, S7 | [`2k8s-edge-managed-planes`](../../changes/2k8s-edge-managed-planes/) |
| S12 | Optional, not scheduled: opt-in sharing of watches between the clients of a node, for a list of resources | R10 | S4; started only if S10 shows the need | [`2k8s-kube-api-shared-watches`](../../changes/2k8s-kube-api-shared-watches/) |
| S13 | Kubernetes conformance tests on edge nodes: runner, explained exceptions, comparison with core and KubeEdge nodes | R3, R9 | none for the runner; S2, S3, S5, S6 for a run | [`2k8s-edge-conformance`](../../changes/2k8s-edge-conformance/) |
| S14 | Any conformant cluster: no dependence on MicroK8s, one manifest, kubelet access without apiserver flags, install without 2k8s, tests on kubeadm, k3s and MicroK8s | R14 | S2, S3 | [`2k8s-edge-any-cluster`](../../changes/2k8s-edge-any-cluster/) |
| S15 | The apiserver reaches pods on edge nodes; edge pods reach `kubernetes.default` | R3, R14, R16 | S3, S6, S14 | [`2k8s-edge-pod-access`](../../changes/2k8s-edge-pod-access/) |

S3, S4 and S8 can run in parallel after S2; S5, S6 and S7 in parallel after S4. S10 runs beside
S5–S9 and gates growth past 1000 edges, not the upgrade of today's clusters. Until S9, 2k8s-edge
nodes exist only on dev clusters built from a 2k8s-edge branch.

Why this order:

- **Core first, but with an edge client.** 2k8s-hub alone cannot be tested; the pass-through
  `2k8s-kube-api` is the smallest edge side that proves R2 (a `kubectl get` through the tunnel).
- **Join before the kubelet path.** exec and logs need a kubelet that is a node of the cluster.
- **Cache before discovery, site-local and offline.** All three are behaviours of the cache.
- **Lifecycle before the KubeEdge upgrade.** The conversion is an `EdgeNodeUpgrade` mode, and
  converted nodes must already be manageable without ssh.
- **The upgrade last.** Converting a node must not take anything from it: it needs site-local,
  offline, exec and logs at parity first. Once S9 is in, sites convert at their own pace.

## Open questions

- **Q1** Answered 2026-12-20: the core-side component, which also keeps node status (D13).
- **Q2** A YurtHub spike against MicroK8s before S4 (D1)?
- **Q3** Answered 2026-12-22: 443 by default, 10443 as the alternative, a setting of the cluster (D2).
- **Q4** Answered 2026-12-22: yes, through the node's own `2k8s-kube-api` (D17, S15).
- **Q5** Answered 2026-12-22: no limit by default, one per site or node if wanted (D7).
- **Q6** Answered 2026-12-20: pods restart offline, pod network included (D7: `host-local` on
  `podCIDR` from the `Site`'s range).
- **Q7** Answered 2026-12-22: GHCR for images, GitHub releases for the edge binaries (D15).
- **Q8** Tenant pods with `imagePullPolicy: Always` on edge nodes: should the pod webhook set
  `IfNotPresent` on pods whose image has a digest, so they restart offline (D7)?
- **Q9** Managed control planes (D14): EKS first as planned? Is the private InternalIP
  acceptable for NodePorts (`site-local/nodeport-addresses` serves on InternalIP), or do
  NodePorts move to the `2you.io/public-ip` label alone?
- **Q10** EC2 edge hosts on an EKS control plane (D14): AWS does not support them as Hybrid
  Nodes. Run them as ordinary EKS nodes, with `2k8s-kube-api` for cache and site-local but the
  provider's join; run them as Hybrid Nodes unsupported, which AWS still bills; or keep EC2 edges
  on MicroK8s clusters only? S11's EKS spike (task 1.1a) tries an EC2 host as a Hybrid Node first.
