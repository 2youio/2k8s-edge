# Design

Decisions that concern other stages are in `openspec/reference/2k8s-edge/README.md` (D4, D16). [v] read in the source of
Kubernetes v1.37.0 or tried, [i] inferred, [?] open.

## A1 — One shared port (built)

What it does and why is in D4. Details:

- **After kube-proxy.** Both redirect in the hook `output`; the first NAT of a connection wins. The rule matches a port at any
  address, so before kube-proxy it would take connections to Services with that port.
- **The probe** is a dial to 127.0.0.1 and ::1 at the shared port. No edge node can have these, so the hub answers with a
  banner. It is the check `KubeletAccess`.
- **Waiting for the watch** costs a patch of the hub's own Node per new connection; those that come together share one. Reading all Nodes
  from the apiserver instead would be megabytes per connection in a large cluster. Without an answer in 5 s the connection is refused.
- **The certificate does not help the hub**: TLS 1.3 encrypts it [v: RFC 8446], and there is no server name for an address.

## A2 — A port of its own per node (option, NOT BUILT)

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

## Rejected

- **The egress selector:** needs flags of the apiserver, which kubeadm clusters have to be changed for, and puts the hub on the path of
  webhooks and aggregated APIs.
- **Virtual node addresses:** `InternalIP`, `hostIP` and hostNetwork endpoints are not real. Managed control planes may still need them (S11).
