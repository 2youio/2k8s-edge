# What 2k8s-edge needs of a cluster

Any Kubernetes that passes the conformance tests, of the minor versions 1.34 to 1.37 for now. The
hubs must run where edge nodes can reach one TCP port of theirs, 10443. CI tests kubeadm (kind) and
k3s; MicroK8s too, but that test may still fail.

## Control plane

| Needed | Without it | kubeadm | k3s | MicroK8s |
|---|---|---|---|---|
| The apiservers' addresses in the EndpointSlice `default/kubernetes` | the hub is not ready; `--apiserver` names one instead | default | default | default |
| `--authorization-mode=Node,RBAC` and `NodeRestriction` | whoever takes an edge node over can do anything in the cluster | default | default | **to be set** |
| `--enable-bootstrap-token-auth` | nodes cannot join | default | default | **to be set** |
| A signer of `kube-apiserver-client-kubelet` and `kubelet-serving` requests: kube-controller-manager with the cluster's CA key | nodes cannot join; no `exec` and `logs` | default | default | default |
| A signer for `kubernetes.default` on edge nodes, whose CA is in `kube-root-ca.crt`, [see below](#pods-that-use-the-api) | pods on edge nodes cannot use the API with in-cluster configuration | default | default | default |
| A way to the kubelets, see below | no `exec`, `logs`, `port-forward` and metrics of edge nodes | nothing to set | `egress-selector-mode: disabled` | nothing to set |
| `--node-monitor-grace-period=180s` (kube-controller-manager) | short breaks of a link make a node `NotReady` | to be set, optional | to be set, optional | to be set, optional |
| podCIDRs for edge nodes | their pods do not start | kube-controller-manager gives them, if the cluster has a pod subnet | the same | `--default-pod-cidr` or a `Site` |

Either kube-controller-manager gives podCIDRs (`--allocate-node-cidrs`), or `2k8s-hub` does, with
`--default-pod-cidr` or the ranges of `Site`s. Do not use both: the first to write wins, and each
could give out what the other has given. kube-controller-manager with `--allocate-node-cidrs` also does not start
again while a node has a podCIDR outside of its `--cluster-cidr`.

The CA of the apiserver's certificate and the CA of client certificates may be two, as in k3s. The
hub reads the second one from the ConfigMap `kube-system/extension-apiserver-authentication`, which
every apiserver writes; `--client-ca` names a file instead.

`2k8s-hub` checks this from inside the cluster, again and again, and says what is missing and what
does not work because of it: in conditions and events of its Pods, and in the metric
`edge_hub_cluster_check`.

```sh
kubectl -n 2k8s-edge describe pods -l app.kubernetes.io/name=2k8s-hub
```

| Condition | False when |
|---|---|
| `edge.2you.io/KubeletAccess` | what this host dials at the kubelet port of the edge nodes does not arrive at the hub |
| `edge.2you.io/NodeCertificates` | requests for kubelet certificates stay unapproved or unsigned; `Unknown` while no new edge node has asked lately |
| `edge.2you.io/PodCertificates` | certificates for `kubernetes.default` on edge nodes are refused, stay unsigned, or are signed by a CA that pods do not trust; `Unknown` while no node has asked lately |
| `edge.2you.io/Authorization` | the apiserver allows the hub what no role gives it |

## The way to the kubelets

The apiserver opens connections to kubelets for `exec`, `logs`, `port-forward` and metrics. An edge
node cannot be dialled, so these have to end up at the hub.

Edge nodes keep their real `InternalIP`. All their kubelets have one port, **10450**, and no other node has it. On
the control plane's hosts one nftables rule turns what the host dials at this port, at any address, over to the hub on
127.0.0.1. The hub finds the edge node by the address dialled. TLS runs from the apiserver to the kubelet.

- **Why 10450:** Kubernetes uses 10250 to 10259, KubeEdge 10350 and up, k3s 6443 and 6444, MicroK8s 16443, 19001 and
  25000, OpenShift 9000 to 9999, NodePorts begin at 30000 and Linux' outgoing ports at 32768. IANA has assigned nobody 10444 to
  10499. `--kubelet-port` changes it, in both containers of the hub; the kubelets' config must have the same. If they
  differ, the node has the condition `EdgeKubeletUnreachable`.
- The rule catches only what the host's own processes send: neither pods nor other hosts get in. The kernel
  removes it with the process that made it (Linux 5.12 and newer; before that the process does it at its end).
- It comes after kube-proxy's rules, so a Service with the port 10450 still leads to its pods. With kube-proxy in IPVS
  mode it does not from the control plane's hosts: do not use the port for Services there. Anything else that these hosts
  dial at port 10450 does not get there either.
- The hosts need Linux with nftables, and a route for the edge nodes' addresses: a default route is enough. A host
  without IPv6 cannot reach edge nodes with an IPv6 `InternalIP`; `KubeletAccess` tells.
- The apiserver must dial `InternalIP`: `--kubelet-preferred-address-types` with it first, as kubeadm, k3s and MicroK8s have
  it. Without the flag the apiserver takes the node's `Hostname`. It must have no egress selector for `cluster` either.
  `KubeletAccess` sees neither: it is a dial of the hub, not of the apiserver.
- Clients that dial kubelets from pods, such as metrics-server, do not get through. Run metrics-server with
  `hostNetwork: true` on a control plane node and `--kubelet-use-node-status-port`, or point it at `--kubelet-proxy-listen`.
  The second is better with many edge nodes: a hub that stops does not wait for its idle connections.

### Two nodes with one address

A node is found by its address alone, and it reports that address itself.

**The same address twice.** The hub refuses connections to all edge nodes that share an `InternalIP`; everything else on
them goes on. Each has the condition `EdgeKubeletUnreachable` and an event, which name the others. This also happens by
chance, with nodes behind different NATs. Give one of them another address: on its host add one that is unique, such as
`ip address add 10.99.0.7/32 dev lo`, made permanent, and label the node `edge.2you.io/node-ip=10.99.0.7`.

**A node that was taken over** can use this:

- It can report the address of one other edge node at a time, as only the first `InternalIP` counts, and so cut off `exec`,
  `logs`, `port-forward` and metrics of that node, open sessions included. It cannot stop its pods, nor reach nodes of the core.
- It can take an address that another node has just given up, and get what is meant for that one. Before each new connection
  the hub makes sure that it knows all changes of Nodes until then, and it closes open connections when their address goes to
  another node. What remains is the time until the hub hears of that change, normally milliseconds: a request that the
  apiserver sends in it on a connection already open goes to the node that had the address before.

What you can do:

- Look at the condition, the event and the hub's log, and the metric `edge_hub_kubelet_connects_total` with the result `shared_address`.
  Delete the Node that does not belong there: the hub then refuses it, and the other is reached again.
- Set `--kubelet-certificate-authority` on the apiserver, if all your kubelets have certificates of the cluster's CA. By
  default kubeadm's does not check them, on edge nodes as on all others. With it, a node gets nothing at an address for which it has
  no certificate. The hub approves certificates for the addresses that a node reports, so this narrows the gap and does not close it.

## The network of the core

2k8s-edge does not connect pods of the core with pods of the edge. The CNI of the core must live with
nodes that it does not run on:

- Its DaemonSet and those of kube-proxy, monitoring and the like that are not for the edge must stay off nodes with
  the label `capability.2you.io/edge-agent`: [install.md](install.md) has a patch.
- A CNI that makes a route to each Node's podCIDR through its `InternalIP` gets routes it cannot make.
  Kind's kindnet stops because of that; Flannel and Calico look only at nodes they run on.
- An edge pod's address may be the same as in another cluster, but not as in this one: podCIDRs are the cluster's.

Calico is optional. If its `IPPool`s are there, `2k8s-hub` keeps its own podCIDRs out of them.

## Cloud providers

A cloud controller manager deletes Nodes for which its cloud has no machine. That shuts an edge node out:
the hub refuses its certificate, and it must join again with a new token. Such a controller must leave
nodes with the label `capability.2you.io/edge-agent` alone; if it cannot, do not run its node lifecycle controller.

## An edge node

- Linux with systemd, containerd with the systemd cgroup driver, `iptables`, `ip`; the kernel module
  `dummy` for the pods' way to the API and the node's DNS.
- A CNI that works without the core and takes the pod's addresses from the node's podCIDR, a kube-proxy
  and a DNS server on the node. `2k8s-edge-daemonsets.yaml` has simple ones, which need the standard CNI
  plugins `ptp`, `host-local`, `portmap` and `loopback` in `/opt/cni/bin`.
- They must reach the API at `https://127.0.0.1:10550`, with the CA in the ConfigMap `2k8s-kube-api-ca`: this is what
  answers without the core.
- Pods must be able to connect to 169.254.20.11:10550 on their host, which is where `kubernetes.default` leads on
  an edge node: a firewall on the host, or a CNI that closes the host to its pods, must let them. The host must use the
  address for nothing else; `--pod-listen` of `2k8s-kube-api` changes it.
- An `InternalIP` that no other edge node has. TCP port 10450 of the host, for the kubelet.
- Outgoing TCP to the hub. Nothing incoming.

## Pods that use the API

A pod with in-cluster configuration needs no change. The Service `default/kubernetes` keeps its address,
and on an edge node its only endpoint is the node's `2k8s-kube-api`, whether the node is in a site or not. The pod
sends its own token, and reads what it has read before when the node is offline.

Nothing in the pod differs from other nodes: its `ca.crt` is the cluster's. The node has a certificate for the
Service's names and address, which the cluster signs. The key is made on the node and does not leave it.

- **The signer** is `kubernetes.io/kubelet-serving` by default. With kubeadm, k3s and MicroK8s it signs with the CA in
  `kube-root-ca.crt`. If another signer does that in your cluster, name it in `--pod-signer` of `2k8s-hub` and in `POD_SIGNER` of
  each node, and give `2k8s-hub` the right to approve for it:

  ```yaml
  - apiGroups: [certificates.k8s.io]
    resources: [signers]
    resourceNames: [beta.eks.amazonaws.com/app-serving]
    verbs: [approve]
  ```

  That one is for EKS, whose `kubernetes.io/kubelet-serving` signs only for EC2 instances. It has signed for the address
  169.254.20.11 there, on EKS 1.35, with the CA of `kube-root-ca.crt`; names were not tried. A signer must
  keep the subject and all names of the request. Look at the condition `PodCertificates` after the first node has joined: a node
  whose request is refused asks again every half minute, and one whose certificate is of a CA that pods do not trust about every hour. `--pod-listen=` turns all of it off.
- **`2k8s-hub` approves** only what the node itself asks for, and only for exactly the names of
  `default/kubernetes`, the Service's address and 169.254.20.11. The name with the cluster's domain must be in the apiserver's own
  certificate too, as is the default; else set `clusterDomain` in the kubelets' config right.
- **Without a certificate** connections of pods fail in the TLS handshake: before the cluster has signed the first one, also when a
  node starts offline then, and once it has expired. `2k8s-kube-api` logs why, and
  `https://127.0.0.1:10550/healthz?verbose` on the node shows it.
- **It is renewed** after 70 to 90% of its life, which is a year by default (`--cluster-signing-duration`). A node offline for longer
  than what is left gets a new one when it is back.
- **A node that was taken over.** Its certificate passes for `kubernetes.default` with every pod of the cluster, on the core too, until it
  expires. It is of use only to someone who can also redirect those pods' traffic, and who then gets their tokens.
  Kubernetes cannot revoke a certificate, and deleting the Node does not end it. You can:
  - delete the Node: the host gets no further certificate through the hub. Where it can reach the apiserver directly, its kubelet's
    certificate still lets it register again, until that expires too;
  - set a shorter `--cluster-signing-duration` beforehand. It also shortens
    [the time a node can be offline](../README.md#how-long-a-node-can-stay-disconnected);
  - replace the cluster's CA, if the certificate must not count any more.
- A NetworkPolicy that allows egress to the apiserver by address must allow 169.254.20.11 on edge nodes.
- Requests without a token get `401`, also those that the apiserver answers to anyone, such as `/version`;
  `/healthz`, `/livez` and `/readyz` are those of `2k8s-kube-api`.
- A cluster whose `default/kubernetes` has an IPv6 address has no such way.
