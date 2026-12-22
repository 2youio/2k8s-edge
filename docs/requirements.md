# What 2k8s-edge needs of a cluster

Any Kubernetes that passes the conformance tests, of the minor versions 1.34 to 1.37 for now. The
hubs must run where edge nodes can reach one TCP port of theirs, 10443. CI tests kubeadm (kind) and
k3s; MicroK8s has a preset, whose test may still fail.

## Control plane

| Needed | Without it | kubeadm | k3s | MicroK8s |
|---|---|---|---|---|
| An apiserver address for the hub | the hub does not start | `127.0.0.1:6443` | `127.0.0.1:6443` | `127.0.0.1:16443` |
| `--authorization-mode=Node,RBAC` and `NodeRestriction` | whoever takes an edge node over can do anything in the cluster | default | default | **to be set** |
| `--enable-bootstrap-token-auth` | nodes cannot join | default | default | **to be set** |
| A signer of `kube-apiserver-client-kubelet` and `kubelet-serving` requests: kube-controller-manager with the cluster's CA key | nodes cannot join; no `exec` and `logs` | default | default | default |
| A way to the kubelets, see below | no `exec`, `logs`, `port-forward` and metrics of edge nodes | nothing to set | two files | flags |
| `--node-monitor-grace-period=180s` (kube-controller-manager) | short breaks of a link make a node `NotReady` | to be set, optional | in the preset | to be set, optional |
| podCIDRs for edge nodes | their pods do not start | kube-controller-manager gives them, if the cluster has a pod subnet | the same | `--default-pod-cidr` or a `Site` |

Either kube-controller-manager gives podCIDRs (`--allocate-node-cidrs`), or `2k8s-hub` does, with
`--default-pod-cidr` or the ranges of `Site`s. Do not use both: the first to write wins, and each
could give out what the other has given.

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
| `edge.2you.io/KubeletAccess` | what this host's apiserver sends to edge kubelets does not arrive at the hub |
| `edge.2you.io/NodeCertificates` | requests for kubelet certificates stay unapproved or unsigned; `Unknown` while no new edge node has asked lately |
| `edge.2you.io/Authorization` | the apiserver allows the hub what no role gives it |

## The way to the kubelets

The apiserver opens connections to kubelets for `exec`, `logs`, `port-forward` and metrics. An edge
node cannot be dialled, so these have to end up at the hub.

| | Egress selector | Virtual node addresses |
|---|---|---|
| Flags of the hub | `--egress-socket` | `--virtual-node-cidr` |
| Flags of the apiserver | `--egress-selector-config-file`, and `--kubelet-preferred-address-types` with `Hostname` first | none |
| The hub runs | on every control plane host, with a directory shared with the apiserver | on every control plane host, on the host's network |
| Rights on the host | none | `NET_ADMIN`, in a container of its own |
| Nodes keep their real `InternalIP` | yes | no |

**Virtual addresses.** Each edge node gets an address from a range that exists nowhere, such as
198.18.0.0/16. The leading hub writes it into the node label
`edge.2you.io.node-restriction.kubernetes.io/virtual-ip`, which a kubelet may not write. The node agent puts it on
a link of the edge's host with nothing behind it, and the kubelet reports it as `InternalIP`. On the control
plane's hosts one nftables rule turns connections to the range, kubelet port only, over to the hub on
127.0.0.1, and the hub finds the node by the label. TLS runs from the apiserver to the kubelet.

- The rule catches only what the host's own processes send: neither pods nor other hosts get in. The kernel
  removes it with the process that made it (Linux 5.12 and newer; before that the process does it at its end).
- The hosts need Linux with nftables and a route for the range: a default route is enough.
- Pods on the host's network of an edge node have the virtual address as their IP. Endpoints made
  of it, a hostNetwork pod behind a Service, work on that node only.
- Clients that dial kubelets by `InternalIP` from pods, such as metrics-server, do not get through. Run
  metrics-server with `hostNetwork: true` on a control plane node, or point it at `--kubelet-proxy-listen`.
- By default kubeadm's apiserver does not check kubelets' certificates (no `--kubelet-certificate-authority`), on edge nodes
  as on all others. Set the flag, if all your kubelets have certificates of the cluster's CA.

**Why not another way.** Giving the hub's host the addresses themselves would open the host's other
ports under the nodes' names, and the port of its own kubelet is taken. A port on the hub's host for
each node keeps real addresses, but needs as many free ports as there are edge nodes, and could not be routed by a
cloud's network later. Names that lead to the hub need an apiserver flag, and then the
egress selector does more.

## The network of the core

2k8s-edge does not connect pods of the core with pods of the edge. The CNI of the core must live with
nodes that it does not run on:

- Its DaemonSet and those of kube-proxy, monitoring and the like that are not for the edge must stay off nodes with
  the label `capability.2you.io/edge-agent`: [install.md](install.md) has a patch.
- A CNI that makes a route to each Node's podCIDR through its `InternalIP` gets routes it cannot make.
  Kind's kindnet stops because of that; Flannel and Calico look only at nodes they run on.
- The range of the virtual addresses must be used nowhere in the cluster and its networks.
- An edge pod's address may be the same as in another cluster, but not as in this one: podCIDRs are the cluster's.

Calico is optional. If its `IPPool`s are there, `2k8s-hub` keeps its own podCIDRs out of them.

## Cloud providers

A cloud controller manager deletes Nodes for which its cloud has no machine. That shuts an edge node out:
the hub refuses its certificate, and it must join again with a new token. Such a controller must leave
nodes with the label `capability.2you.io/edge-agent` alone; if it cannot, do not run its node lifecycle controller.

## An edge node

- Linux with systemd, containerd with the systemd cgroup driver, `iptables`, `ip`; the kernel module
  `dummy` for virtual addresses and the node's DNS.
- A CNI that works without the core and takes the pod's addresses from the node's podCIDR, a kube-proxy
  and a DNS server on the node. `2k8s-edge-daemonsets.yaml` has simple ones, which need the standard CNI
  plugins `ptp`, `host-local`, `portmap` and `loopback` in `/opt/cni/bin`.
- They must reach the API at `https://127.0.0.1:10550`, with the CA in the ConfigMap `2k8s-kube-api-ca`: this is what
  answers without the core.
- Outgoing TCP to the hub. Nothing incoming.
