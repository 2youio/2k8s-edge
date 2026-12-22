# Tasks

## 1. Spikes (each gates its provider)

- [ ] 1.1 EKS: a test cluster with a `HYBRID_LINUX` access entry and a remote node network; a kubelet behind NAT, reached at a private address routed to a test hub; 24 hours untouched
- [ ] 1.1a EKS, EC2 host as a Hybrid Node (Q10): an EC2 edge host in another VPC, joined the same way as 1.1. Record whether it joins, whether anything reacts to it being on EC2 (instance metadata, EKS add-ons' placement by compute type), whether it is billed the hybrid fee, and whether it stays Ready and untouched for 24 hours. Then decide Q10 from the result
- [ ] 1.2 GKE: a Standard cluster; register a node with no VM (providerID empty, then one naming no instance); 24 hours; which address the Konnectivity agents dial; whether a route to an internal passthrough load balancer reaches the hub
- [ ] 1.2a GKE: with control-plane node creation (the default from 1.37.2-gke.1606000), can a Node be created for an outside kubelet at all, e.g. by 2k8s-hub's own identity, and does the kubelet then keep it
- [ ] 1.3 AKS: a flex node behind NAT; how it authenticates (managed identity, Arc, service principal); whether its overlay is dialled from the node and needs nothing inbound (R2); whether exec and logs work without our private address; 24 hours untouched; whether its identity works through our tunnel
- [ ] 1.4 AKS docs: the flex node join and network requirements on Microsoft Learn (the preview posts give no detail), and flex node pricing from the Azure AKS pricing page (no per-node fee found on 2026-12-20)
- [ ] 1.4a On EKS, AKS and GKE: the `exp` of a default pod token (`expirationSeconds: 3607`) against its TokenRequest status; the lifetime of the kubelet's certificate there. Both go into the provider's support statement (D7, M7)
- [ ] 1.5 Record results in design.md and the reference; drop providers that fail

## 2. Common

- [ ] 2.1 Settings of `2k8s-hub`: provider, private node range, identity mode; hubs on worker nodes
- [ ] 2.2 Private address per node: allocation by 2k8s-hub, dummy interface and `--node-ip` by the node agent
- [ ] 2.3 Hub listener for the private range at the shared kubelet port, into the tunnel; lookup by address as in D4
- [ ] 2.4 Option, for any cluster: a kubelet port per node (M8)

## 3. EKS

- [ ] 3.1 Route management: one prefix per hub, moved on hub loss
- [ ] 3.2 IAM Roles Anywhere credentials on the edge; CONNECT allow-list for IAM endpoints; access entries, documented
- [ ] 3.3 Live: exec, logs, port-forward, a long partition, NodeRestriction

## 4. GKE and AKS (only if their spikes pass)

- [ ] 4.1 Impersonating kubelet proxy in the hub, impersonation RBAC limited to nodes
- [ ] 4.2 Routes and load balancers per provider
- [ ] 4.3 Live: the same as 3.3

## 5. Specs

- [ ] 5.1 Delta for `2k8s-edge/kubelet-access`; what is known of NodePorts on private addresses (Q9)
