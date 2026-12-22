# Proposal

Stage S11 of `openspec/reference/2k8s-edge/README.md` (R14; decisions D14, D16). Needs S2, S3, S7 and S14.
**Nothing of it is built.** It takes the shared port and the lookup by address from S3, and adds private node addresses, the
providers' routes and identities.

## Why

2k8s-edge should also run with a managed control plane: EKS, GKE or AKS instead of MicroK8s.
There we cannot set control plane flags, and nothing of ours runs on control plane hosts. Two
pieces of the design depend on that:

- **Kubelet access (D4)** uses a rule on the control plane's hosts.
- **Node identity (D3, S2)** uses bootstrap tokens and the kube-controller-manager's kubelet CSR
  signer.

The tunnel, the cache, discovery, site-local, offline operation, the CRDs and APF all use only the
Kubernetes API and carry over.

What the providers offer (checked 2026-12-20, URLs in design.md):

- **EKS** joins outside machines as Hybrid Nodes, on your own bare metal or VMs only: AWS does
  not support them on EC2, Local Zones, Outposts or other clouds (Q10 of the reference for our
  EC2 edges). There is no cloud controller for them, so nothing deletes a Node for having no EC2
  instance. They get IAM credentials from SSM or IAM Roles
  Anywhere, and an access entry of type `HYBRID_LINUX` maps them to `system:node:<session>`. The
  control plane reaches kubelets through its ENIs in the cluster VPC, so VPC route tables apply.
  It needs inbound 10250 from the EKS ENIs to the remote node CIDR, which R2 rules out for a real
  edge address but not for a private one of ours.
- **GKE** documents no way to add machines outside its node pools to a Standard cluster. Its
  control plane reaches nodes over a Konnectivity tunnel.
- **AKS** has flex nodes (design.md M6), in public preview since 2026-09-22. They are machines on premises, at
  the edge or in other Azure regions, joined with managed identity, Azure Arc or a service
  principal, "over an encrypted overlay network". The docs don't say who dials whom.
- **GKE**, from 1.37.2-gke.1606000, creates Nodes from the control plane by default, and "an
  admission controller rejects any requests from the `kubelet` to create the `Node` object".

## What Changes

- **Kubelet access by a private node address.** Each edge node gets a unique address from a
  cluster's private node range, given by 2k8s-hub, set as its kubelet `--node-ip` on a dummy interface (D14). The
  provider's network routes the range to the hubs:
  - **EKS**: a VPC route table. The range is split into one prefix per hub. When a hub stops,
    2k8s-hub moves its prefix to a live hub. The range is the cluster's remote node network,
    and so must be in RFC 1918 or 100.64.0.0/10 [v: AWS docs].
  - **GKE**: a custom static route with an internal passthrough load balancer as next hop [?].
  - **AKS**: a user-defined route to an internal load balancer frontend [?].

  The hub that receives a connection to `<private address>:10450` sends it into that node's tunnel
  as a `kubelet` stream (through a peer when another hub holds it). TLS still runs end to end, and
  no edge is reached at its real address.
- **Node identity per provider:**
  - **EKS: Hybrid Nodes identity, without AWS's node tooling.** Under a `HYBRID_LINUX` access
    entry the node is `system:node:<name>`, so the Node authorizer and NodeRestriction apply as
    on MicroK8s. Neither `nodeadm` nor AWS's credential helpers go on the node (D12).
    `2k8s-kube-api` itself:
    - holds an X.509 certificate from a 2k8s-edge CA that is an IAM Roles Anywhere trust anchor;
    - gets temporary credentials from Roles Anywhere;
    - mints the EKS token (a presigned STS `GetCallerIdentity`);
    - adds that token to the kubelet's requests on their way upstream.

    The kubelet only talks to `2k8s-kube-api` locally. The Roles Anywhere and STS endpoints are
    reached through the tunnel, as CONNECT targets the hub allows.
  - **EKS: what AWS's side provides.** The identity mapping, the absence of a cloud controller for
    these Nodes, and the cluster's remote node network setting, which names the private range. No
    AWS component runs on the edge or in the cluster for them. Edges registered this way are billed
    the Hybrid Nodes fee.
  - **AKS: the flex node identity** (M6), if the spike shows it works for a node behind NAT
    through our tunnel; else as GKE. If the flex node overlay is dialled from the node and needs
    nothing inbound, kubelet traffic may use it instead of our private address. Flex nodes have
    no published fee yet: the price is checked in task 1.4.
  - **GKE (and AKS if flex nodes don't fit): the hub as node-identity proxy.** The edge's kubelet presents a client
    certificate of a 2k8s-edge CA to 2k8s-hub. The hub terminates that TLS and forwards the request
    with `Impersonate-User: system:node:<name>` and `Impersonate-Group: system:nodes`. The Node
    authorizer and NodeRestriction then apply to the impersonated node. This is the one place
    where D2 does not hold: on these providers the hub sees the kubelet's traffic in plaintext and
    holds impersonation rights limited to `system:node:*` and `system:nodes`. Pods' own tokens
    still pass through as bytes.
- **Provider node lifecycle:** the provider's cloud controller manager may delete a Node that has
  no VM behind it [i: upstream cloud node lifecycle controller]. S11 starts with a spike per
  provider: register a node with no VM, leave it for 24 hours, and check what the provider does
  with it. A provider where this cannot be stopped is dropped from S11.
- **Provider settings in `envs/<name>.yaml`**: the control plane type (`microk8s`, `eks`, `gke`,
  `aks`), the private node range, and the identity mode. The core installer and 2k8s-hub read them.
- **Supported order:** EKS first, then AKS (flex nodes), since both have a documented node
  identity. GKE only if its spike passes.

## Capabilities

### New Capabilities

- `2k8s-edge/managed-control-planes`: what 2k8s-edge needs from, and does on, EKS, GKE and AKS.

### Modified Capabilities

- `site-local/nodeport-addresses`: on managed control planes InternalIP is the private address,
  so NodePorts are served on `2you.io/public-ip` and the node's real address (Q9). The delta will
  be written when this stage starts.

## Impact

- `cmd/2k8s-hub`:
  - the listener for the private addresses and per-provider route management;
  - for EKS, the CONNECT allow-list for IAM endpoints;
  - for GKE and AKS, the impersonating kubelet proxy.
- `cmd/2k8s-kube-api`:
  - the dummy interface and `--node-ip`;
  - Roles Anywhere credentials and EKS token minting, added to the kubelet's upstream requests
    (EKS).
- Core installer: a control plane type branch. For EKS: access entries, the remote node network,
  VPC routes. For GKE: routes and the load balancer. For AKS: UDRs and the load balancer.
- `envs/*.yaml` keys; provisioning for clusters on a managed control plane is a separate
  provisioning-api change.
