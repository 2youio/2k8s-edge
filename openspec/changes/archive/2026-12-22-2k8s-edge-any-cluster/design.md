# Design

Decisions that concern other stages are in `openspec/reference/2k8s-edge/README.md` (D4, D16). [v] read in the source of
Kubernetes v1.37.0 or tried, [i] inferred, [?] open.

## A1 — One shared port

What it does and why is in D4. Details:

- **After kube-proxy.** Both redirect in the hook `output`; the first NAT of a connection wins. The rule matches a port at any
  address, so before kube-proxy it would take connections to Services with that port.
- **The probe** is a dial to 127.0.0.1 and ::1 at the shared port. No edge node can have these, so the hub answers with a
  banner. It is the check `KubeletAccess`.
- **Waiting for the watch** costs a patch of the hub's own Node per new connection; those that come together share one. Reading all Nodes
  from the apiserver instead would be megabytes per connection in a large cluster. Without an answer in 5 s the connection is refused.
- **The certificate does not help the hub**: TLS 1.3 encrypts it [v: RFC 8446], and there is no server name for an address.

## A2 — A port of its own per node

Not built: an option of S11, see design.md of `2k8s-edge-managed-planes`, M8.

## Rejected

- **The egress selector:** needs flags of the apiserver, which kubeadm clusters have to be changed for, and puts the hub on the path of
  webhooks and aggregated APIs.
- **Virtual node addresses:** `InternalIP`, `hostIP` and hostNetwork endpoints are not real. Managed control planes may still need them (S11).
