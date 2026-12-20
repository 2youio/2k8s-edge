# Proposal

Stage S3 of `openspec/reference/2k8s-edge/README.md` (R3; decision D4). Needs S2.

## Why

Operators need `kubectl exec`, `logs`, `attach` and `port-forward` on edge pods, and
metrics-server needs the kubelet's resource metrics. kube-apiserver reaches a kubelet by the
node's address, which for an edge node is behind NAT. Today cloudstream and a DNAT on every core
node carry exec and logs; port-forward is untested.

## What Changes

- **kube-apiserver's egress selector**: each core node's apiserver sends `cluster` egress as HTTP
  CONNECT over a Unix socket to its own node's 2k8s-hub.
- **2k8s-hub routes CONNECT by node name**: a target naming a 2k8s-edge node goes into that
  node's tunnel (through the hub holding it) as a `kubelet` stream; any other target
  (core nodes, KubeEdge nodes' tunnel ports, pods, services, webhooks) is dialled directly, as
  the apiserver would.
- **Addresses by name**: `--kubelet-preferred-address-types=Hostname,InternalIP,InternalDNS,ExternalDNS,ExternalIP`,
  and 2k8s-edge kubelets report their node name as `Hostname`. A target naming any other node is
  dialled at that Node's `InternalIP` (2k8s-hub watches Nodes: `nodes list/watch` added to its
  RBAC), so core nodes and KubeEdge nodes keep working; for a KubeEdge node, the core node's
  `TUNNEL-PORT` DNAT in `OUTPUT` still sends it to cloudstream [i: 2k8s-hub is `hostNetwork`, so
  its connections pass `OUTPUT`; checked live in task 5.2].
- **`2k8s-kube-api` splices `kubelet` streams to `127.0.0.1:10250`**. TLS runs end to end between
  the apiserver and the kubelet.
- **metrics-server** reaches 2k8s-edge kubelets through 2k8s-hub as an HTTP proxy (D4) [?].

## Capabilities

### New Capabilities

- `2k8s-edge/kubelet-access`: how the core reaches the kubelets of 2k8s-edge nodes.

### Modified Capabilities

None. KubeEdge nodes keep cloudstream until S9 removes it.

## Impact

- Core installer: the egress selector config file and the two apiserver flags in
  `args/kube-apiserver` on each core node, applied one node at a time (an apiserver restart each).
- 2k8s-hub: the CONNECT listener on a Unix socket in `/var/snap/microk8s/common/`, the `kubelet`
  stream type, direct dialling, metrics per target class.
- metrics-server manifest (`ke/metrics-server`).
- `ke/tests`: live tests of exec, logs (follow), attach, port-forward and `kubectl top node`.
