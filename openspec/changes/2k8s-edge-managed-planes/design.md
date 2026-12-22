# Design

Cross-stage decisions are in `openspec/reference/2k8s-edge/README.md` (D14 for this stage).

## Sources (read 2026-12-20)

- EKS Hybrid Nodes credentials and access entries:
  <https://docs.aws.amazon.com/eks/latest/userguide/hybrid-nodes-creds.html>,
  <https://docs.aws.amazon.com/eks/latest/userguide/hybrid-nodes-cluster-prep.html>. Credentials
  come from SSM or IAM Roles Anywhere; a `HYBRID_LINUX` entry maps to `system:node:{{SessionName}}`.
- EKS Hybrid Nodes networking:
  <https://docs.aws.amazon.com/eks/latest/userguide/hybrid-nodes-networking.html>. EKS ENIs are in
  the cluster subnets and VPC routes to the remote node CIDRs are required. Inbound 10250 is
  needed from the EKS cluster IPs to the remote node CIDRs.
- GKE cluster trust:
  <https://docs.cloud.google.com/kubernetes-engine/docs/concepts/cluster-trust.md.txt>. The control
  plane reaches nodes "over a Konnectivity proxy tunnel". The cluster architecture page describes
  Standard-cluster nodes as Compute Engine VMs that GKE creates, and mentions no other kind.
- Kubernetes: kube-apiserver does not verify kubelet serving certificates unless
  `--kubelet-certificate-authority` is set
  (<https://kubernetes.io/docs/concepts/architecture/control-plane-node-communication/>).
  ValidatingAdmissionPolicy is stable since 1.30.
- EKS Hybrid Nodes placement and lifecycle:
  <https://docs.aws.amazon.com/eks/latest/userguide/hybrid-nodes-overview.html> (not supported on
  cloud infrastructure, EC2 included);
  <https://docs.aws.amazon.com/eks/latest/userguide/hybrid-nodes-concepts-kubernetes.html> ("there
  is no CCM for hybrid nodes", providerID `eks-hybrid:///…`).
- AKS flex nodes: <https://blog.aks.azure.com/2026/09/22/flex-nodes-for-aks>,
  <https://techcommunity.microsoft.com/blog/appsonazureblog/announcing-flex-nodes-for-aks-preview-in-azure-portal/4569460>
  (public preview; on premises, edge or other regions; managed identity, Azure Arc or service
  principal; "encrypted overlay network", technology and direction not stated).
- GKE control-plane node creation:
  <https://docs.cloud.google.com/kubernetes-engine/security/control-plane-node-creation> (default
  for new clusters from 1.37.2-gke.1606000; kubelet Node creation rejected by admission).
- Not yet read: the AKS flex node docs on Microsoft Learn (task 1.4), and which address GKE's
  Konnectivity agents dial.

## M1 — Private node addresses and a route, not real addresses

**Not built.** A managed control plane dials the Node's `InternalIP` (its preferred-address list is the
provider's). Edge addresses are behind NAT, can repeat between sites, and are not routable from
the provider's network. A private address per node, given by 2k8s-hub and routed to the hubs, fixes all three. kubelet accepts
`--node-ip` only for an address on a local interface [i], so `2k8s-kube-api` puts it on a dummy interface. Traffic to it
from the edge itself stays local.

- **Reused from D4:** the shared kubelet port, the lookup by address, the wait for the watch, the tunnel. The route replaces the
  rule. The hub gives the address, in a label that kubelets cannot write, so equal addresses and false claims do not arise.
- **The range** is a setting. On EKS remote node networks must be in RFC 1918 or 100.64.0.0/10 [v: AWS docs]; it must
  not overlap the VPC, the Services and the pods.
- **What shows the private address instead of the real one:** `status.hostIP`; the IP of hostNetwork pods and the endpoints made
  of them, which work on that node only; the addresses that NodePorts are served on (Q9); a CNI that detects a node's address by its
  `InternalIP`, such as Calico with `kubernetes-internal-ip`, which must use another method.

### The alternative: the hub's own address

**Not built.** The Node's `InternalIP` is the address of a hub's host, the kubelet's port is one of its own per node, as in M8, and the hub listens on that port.

| | Private addresses and a route | The hub's address |
|---|---|---|
| Needs of the provider | routes that we may change | only that the control plane reaches the hubs' hosts on the ports |
| hostNetwork pods, `hostIP` | the node's private address | the hub's host: endpoints lead to the wrong machine |
| A hub goes | the route moves | every Node with its address changes, and its certificate if the apiserver checks them |
| Kubelet | `--node-ip` | `--cloud-provider=external`, whose taint the hub must remove [v] |
| Exposure | what the route lets in | up to a port per node on the hub's host |
| Certificates | for the node's own address | for a core host's address, which lets an edge pose as that host |

The first is the plan. The second is for a provider on which no route can be made. Task 1.1 tries the first on EKS.

## M2 — EKS routes: one prefix per hub, moved on failure

A VPC route has one target. The range is split into as many prefixes as there are hubs, each
routed to one hub's ENI, with source/destination check off. A hub that receives a connection for
a node another hub holds forwards it through the peer mesh (S1). When a hub stops, the hubs agree
through the registry that a live hub takes its prefix, and that hub rewrites the route. EC2
route changes take effect in seconds [?]. The alternative, a Gateway Load Balancer, would mean
speaking GENEVE in the hub.

## M3 — Node identity: provider's where documented, impersonation otherwise

On EKS, the Hybrid Nodes identity gives a real `system:node:<name>` user, so nothing in the
authorization model changes.

On GKE there is no documented node identity for outside machines (AKS has flex nodes, used if the spike passes). The alternatives were:

- **A per-node ServiceAccount for the kubelet, with RBAC.** The Node authorizer applies only to
  `system:nodes`, so the kubelet could read every Secret its role allows. A ValidatingAdmissionPolicy
  could limit writes but not reads. Rejected: a compromised edge would read Secrets of other sites.
- **2k8s-hub impersonating the node.** Authorization runs on the impersonated user, so the Node
  authorizer limits the kubelet to its own pods' Secrets and ConfigMaps, and NodeRestriction to its
  own Node and pods [i: upstream impersonation and Node authorizer docs]. The cost is that the hub
  terminates the kubelet's TLS and holds `impersonate` rights limited to users `system:node:*`
  and group `system:nodes`. A compromised hub could then act as any edge node, but not as any
  other user. Chosen, for GKE and AKS only.

## M4 — Provider node lifecycle is the gate

Each provider runs a cloud controller manager whose node lifecycle controller removes Nodes
whose instance no longer exists [i]. How it treats a Node with no providerID, or with one that
names no instance, decides whether GKE and AKS are possible at all. The spike checks this before
any other work for that provider.

## M5 — EKS: AWS gives the identity; transport and tooling are ours

| Piece | Who |
|---|---|
| `system:node:<name>` from an IAM role session (`HYBRID_LINUX` access entry) | AWS [v] |
| No cloud controller deleting the Node | AWS [v] |
| The control plane's ENIs in the cluster VPC, which follow its route tables | AWS [v] |
| Remote node network setting naming the private range | AWS setting, made by the administrator [i: needed for the control plane to send to it] |
| Kubelet, containerd, CNI, kube-proxy on the node | ours (S2, S8), not `nodeadm` |
| Roles Anywhere session and EKS token | `2k8s-kube-api` [?: the token format is the presigned STS URL that `aws eks get-token` makes; check it against the EKS authenticator] |
| Routes from the private range to the hubs, prefix moves on hub loss | 2k8s-hub (M2) |
| `:10450` on private addresses into the tunnel | 2k8s-hub (M1) |

AWS's own path (`nodeadm`, the SSM agent or `aws_signing_helper`, a VPN or Direct Connect to
routable node networks) is replaced end to end. Only the identity and the billing stay AWS's.
Webhooks served by pods on edge nodes cannot be reached by the EKS control plane, because edge
pod networks are not routed [i: Hybrid Nodes docs say the same for non-routable pod networks].

## M6 — AKS flex nodes

Flex nodes are AKS's counterpart to EKS Hybrid Nodes: machines you run join an AKS cluster as
worker nodes, while Azure runs the control plane. They have been in public preview since
2026-09-22 (Azure portal support since November 2026).

| | What the announcements say [v: AKS blog, portal post] | Not found yet |
|---|---|---|
| Where | other Azure regions, on premises, edge; user-managed VMs or servers | other clouds, EC2 |
| Identity | managed identity, Azure Arc or a service principal | which Kubernetes user and groups the node gets |
| Network | the node joins the API server "over an encrypted overlay network"; a community write-up says on-premises machines need a site-to-site VPN, ExpressRoute or equivalent routed connectivity to the cluster's node network [i: windowsforum.com, not Microsoft] | its technology, who dials whom, inbound ports |
| Ownership | "you retain responsibility for the underlying hosts, their security, and network connectivity" | — |
| Price | no flex node fee on the AKS pricing page, per a secondary source [i]; the cluster fee applies (Standard $0.10/h, Premium $0.60/h) | an official per-node or per-vCPU fee; whether GA adds one |
| Offline, limits, CNI | — | behaviour while disconnected, node count limits, CNI and kube-proxy |

They began as `Azure/aks-flex`, archived in June 2026 in favour of `Azure/AKSFlexNode` (not read).

What 2k8s-edge takes from them is the node identity, as with EKS (M5). If the overlay is dialled from
the node and needs nothing inbound (the write-up's routed-connectivity requirement suggests not), it may also carry kubelet traffic without our private address
(R2); the spike (task 1.3) decides. They give no caching proxy, site-local filtering or long
offline operation, so `2k8s-kube-api` stays.

GKE has no counterpart: no way to add outside machines to a GKE cluster was found in its docs or
release notes (searched 2026-12-20). Google's on-premises offerings are separate clusters with
their own control plane (Google Distributed Cloud).

## M7 — Default tokens may live less than a year

S7 starts pods after an offline reboot from their last token, by its own `exp`. That works
because the apiserver extends default tokens to a year. A managed control plane may extend them
by less, or not at all:

- with an external token signer the extension is capped at the signer's maximum lifetime [v:
  Kubernetes v1.38.0, `pkg/controlplane/apiserver/options/options.go:342`];
- the provider sets the apiserver's flags: `--service-account-extend-token-expiration=false`, or
  `--service-account-max-token-expiration` under 3607 s, turns the extension off [v: same version,
  `token.go:270-284`].

What EKS, AKS and GKE do is not known [?]: EKS is said to use 90 days [i]. Task 1.4a reads it from
a real token. On such a provider the token, not the
kubelet's certificate, may be what ends a pod's time offline (D7). The provider's support statement
names the shortest of the two.

## M8 — A port of its own per node (option)

**Not built.** For any cluster, those whose control plane's hosts we have too. It is also the base of M1's alternative.

For clusters whose edge addresses repeat, or whose owners want no trust in the addresses that nodes report.

- **How:** the hub gives each node a port from a range and writes it into a label below `node-restriction.kubernetes.io`, which
  NodeRestriction keeps from kubelets. The agent puts it into the kubelet's config. The rule matches the range, and the hub finds the
  node by the port alone.
- **Gains:** equal addresses work. A node that was taken over can neither cut off another nor get its connections.
- **Limits:** the control plane's hosts must use no port of the range, such as 20000 to 24999: MicroK8s has 25000 [v],
  NodePorts begin at 30000. As many nodes as ports. The port may be taken on an edge host: the agent must test it and ask for another.
  A joining node has its kubelet restarted once.
- **Must be opt-in for a node or a cluster**, not switched on for nodes with equal addresses: else a node could change the port of
  another by claiming its address.
- **Reuses:** the redirect with a range in place of a port, the original address of a connection, the tunnel, the agent's config
  roll-out, and an allocator like that of the podCIDRs. The wait for the watch would not be needed.
