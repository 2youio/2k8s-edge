# What 2k8s-edge needs of a cluster

Any Kubernetes that passes the conformance tests, of the minor versions 1.34 to 1.37 for now. The
hubs must run where edge nodes can reach one TCP port of theirs, 10443. CI tests kubeadm (kind)
and k3s with all of them, and MicroK8s with 1.34.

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
| podCIDRs for edge nodes, unless their CNI needs none | their pods do not start | kube-controller-manager gives them, if the cluster has a pod subnet | the same | `--default-pod-cidr` or a `Site` |

Either kube-controller-manager gives podCIDRs (`--allocate-node-cidrs`), or `2k8s-hub` does, with
`--default-pod-cidr` or the ranges of `Site`s; the latter not while it makes [an `IPPool` for each](install.md#a-calico-ippool-for-each-site). Do not use both: the first to write wins, and each
could give out what the other has given. kube-controller-manager with `--allocate-node-cidrs` also does not start
again while a node has a podCIDR outside of its `--cluster-cidr`.

A CNI with an IPAM of its own, as Calico's, needs no podCIDRs. With `--pod-cidrs=none` `2k8s-hub` gives none, whatever range a `Site` has, and lets
pods on new nodes once their `Site` is `Ready`; nodes keep the podCIDRs they have. It is for the whole cluster. The kube-proxy of the edge nodes then needs
[another `detectLocalMode`](../openspec/reference/calico/README.md#with-calico-ipam), and `pod-ranges` does not reach pods whose addresses are in no podCIDR.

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
| `edge.2you.io/PodAccess` | what this host dials at pods of edge nodes does not arrive at the hub; `Unknown` while it is turned off |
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
- For `--kubelet-proxy-listen=:10448` with `--kubelet-proxy-user=metrics-server` on the hub, metrics-server needs
  `HTTPS_PROXY=https://<hub>:10448`, where `<hub>` is one of the `tunnel-names`, `NO_PROXY` with the apiserver's address, `--kubelet-preferred-address-types=Hostname`, and in `--kubelet-client-certificate` and
  `--kubelet-client-key` a certificate for that user, signed by the CA of client certificates. Kubelets see that user too: it needs the
  ClusterRole `system:metrics-server`. `--kubelet-certificate-authority` must hold the CA in the ConfigMap `2k8s-hub-ca` and that of the kubelets.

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

## From the core to pods on edge nodes

The apiserver opens connections to pods for webhooks, aggregated APIs, and `kubectl proxy` or `kubectl get --raw` with a proxy path.
Those of an edge node it cannot dial. With the key `pod-ranges` in the ConfigMap `2k8s-hub-settings`, or `--pod-ranges` in both
containers of the DaemonSet, they go through the hub. Without it nothing on the hosts changes, and these connections fail.

`pod-ranges` are the IPv4 ranges of the edge nodes' podCIDRs, comma-separated. A range may also hold podCIDRs of core nodes, as when
kube-controller-manager gives all of them out of one range, but **no other addresses**: neither Services, nor pods of a CNI that does not go
by podCIDRs, nor machines. The hub leads only the podCIDRs of edge nodes to itself, but a node writes its own when it is made: one that was
taken over could claim a part of the range that no Node has yet. Where podCIDRs overlap, that of the oldest Node counts.

- **How it works.** On the control plane's hosts the container `redirect` marks what the host's own processes send to these podCIDRs, after
  kube-proxy has put the pod's address in place of the Service's. A routing rule for the mark leads the packets to a socket on the host,
  which the hub has. The node opens the connection to the pod. Pods and other machines do not get in; other processes on
  the host's network do, as they would to pods of the core.
- **The hosts** need Linux with nftables and `nft_tproxy`, a default route, and the bit 0x1000 of packet marks and the
  routing table 10447 for this alone. A rule and a route in that table stay behind if the container is killed; without its nftables table they do nothing.
- **Leave it off where the core already reaches edge pods**, as with a CNI that connects both, or leave those nodes' ranges out.
- **The node** opens connections only to addresses of its own pods. The host's own address in the podCIDR is refused, and so is one that no pod has.
- **Pods on the host's network of an edge node cannot be reached** by webhooks, aggregated APIs and proxies: their address is the node's `InternalIP`, which
  the node reports itself. If that were led to the hub, a node could claim any address that the control plane dials.
- **A node without a tunnel**: the connection ends at once. The apiserver can only say that it was reset; the hub's log has the node's name
  (`pod not reached`), and `edge_hub_pod_connects_total` counts it with `no_tunnel`. While the container `redirect` starts, until
  the hub has told it the podCIDRs, they time out as if this were off.
- **Endpoints on core and edge**: kube-proxy picks one at random, or the apiserver with `--enable-aggregator-routing` and for proxies to
  Services; the hub does not see which others there are. If it is one on an edge node that is away, the call fails until Kubernetes finds the
  node `NotReady` and its pods with it, `--node-monitor-grace-period` later. A webhook that must always answer belongs on the core.
- Tried with kube-proxy in iptables and nftables mode; not with IPVS, and not with Cilium in its place.
- IPv4 only. A pod that listens on the port of the kubelets, 10450, cannot be reached on it.
- A connection that breaks at the pod, or in a tunnel that another hub holds, looks to its client as if the pod had ended it: only an answer without a length suffers. After one side
  has said that it sends no more, the other has 5 minutes.
- An HTTP connection to a pod is not encrypted between the hub and the pod, but for the tunnel: a hub that is taken over can read it. Webhooks and
  aggregated APIs use TLS, which the apiserver checks.

### Limits of this way

None of what could lift them is built or planned.

| Limit | Why | What could be done |
|---|---|---|
| Only what the control plane's hosts dial goes through the hub: ordinary pods of the core do not reach pods on edge nodes | the rule on the host catches what its own processes send | catch what pods send too, on every core node. Edge pods would then see the hub as their client, NetworkPolicies of the core might not apply as expected, and UDP needs more. It would make 2k8s-edge a part of the pod network, which it is not meant to be |
| No pods on the host's network of an edge node | their address is the one that the node reports itself, and a node that was taken over could report one that the control plane uses | lead only addresses and ports that an administrator has approved |
| A pod on a node without a tunnel cannot be called, and calls still go there until Kubernetes finds the node `NotReady` | nothing leads to the pod; the choice between endpoints is not the hub's | the first cannot be changed. The hub could mark such endpoints not ready as soon as the tunnel is gone, but only for clients on the core: in the node's own site the pods still work |

Run webhooks and aggregated APIs of the whole cluster on the core, and none of this matters.

## The network of the core

2k8s-edge does not connect pods of the core with pods of the edge, also not with `pod-ranges`. The CNI of the core must live with
nodes that it does not run on:

- Its DaemonSet and those of kube-proxy, monitoring and the like that are not for the edge must stay off nodes with
  the label `capability.2you.io/edge-agent`: [install.md](install.md) has a patch.
- A CNI that makes a route to each Node's podCIDR through its `InternalIP` gets routes it cannot make.
  Kind's kindnet stops because of that; Flannel and Calico look only at nodes they run on.
- An edge pod's address may be the same as in another cluster, but not as in this one: podCIDRs are the cluster's.

Calico is optional. If its `IPPool`s are there, `2k8s-hub` keeps its own podCIDRs out of them. If edge nodes have it,
[set its preset](../deploy/node/README.md#calico-and-others-that-write-when-they-start): without it they do not start again during an outage.
Calico's own IPAM works offline only with [strict affinity and more settings for the whole cluster](../openspec/reference/calico/README.md#with-calico-ipam) and one more
preset; `host-local` needs neither.

## Cloud providers

A cloud controller manager deletes Nodes for which its cloud has no machine. That shuts an edge node out:
the hub refuses its certificate, and it must join again with a new token. Such a controller must leave
nodes with the label `capability.2you.io/edge-agent` alone; if it cannot, do not run its node lifecycle controller.

## An edge node

- Linux with systemd, containerd with the systemd cgroup driver, `iptables`, `ip`; the kernel module
  `dummy` for the pods' way to the API and the node's DNS.
- A CNI that works without the core and takes the pod's addresses from the node's podCIDR, or Calico as above, a kube-proxy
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

  That one is for EKS, whose `kubernetes.io/kubelet-serving` signs only for EC2 instances. It has signed such a
  request on EKS 1.35, with all names and addresses, for a year, with the CA of `kube-root-ca.crt`. A signer must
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
