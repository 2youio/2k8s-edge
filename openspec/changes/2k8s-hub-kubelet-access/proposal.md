# Proposal

Stage S3 of `openspec/reference/2k8s-edge/README.md` (R3; decision D4). Needs S2.

## Why

Operators need `kubectl exec`, `logs`, `attach` and `port-forward` on edge pods, and
metrics-server needs the kubelet's resource metrics. kube-apiserver reaches a kubelet by the
node's address, which for an edge node is behind NAT. Today cloudstream and a DNAT on every core
node carry exec and logs; port-forward is untested.

## What Changes

- **One port for all edge kubelets**, 10450 by default (D4). The kubelet reports it in its Node with its real `InternalIP`,
  so the apiserver dials `<InternalIP>:10450`.
- **A rule on each control plane host** sends what the host dials at that port to the 2k8s-hub on it. It is a container of its
  own, the only one with `NET_ADMIN`. No flag of the apiserver changes.
- **2k8s-hub finds the node by the address dialled** and splices the connection into that node's tunnel (through the hub
  holding it) as a `kubelet` stream. Core nodes, KubeEdge nodes, webhooks and Services are not on this path.
- **Refusals**: two edge nodes with one address, and addresses that no edge node has.
- **`2k8s-kube-api` splices `kubelet` streams to the kubelet's port on 127.0.0.1.** TLS runs end to end between
  the apiserver and the kubelet.
- **metrics-server** runs on a control plane host's network, or reaches edge kubelets by node name through the hub's HTTPS proxy,
  `--kubelet-proxy-listen`.

## Capabilities

### New Capabilities

- `2k8s-edge/kubelet-access`: how the core reaches the kubelets of 2k8s-edge nodes.

### Modified Capabilities

None. KubeEdge nodes keep cloudstream until S9 removes it.

## Impact

- Core installer: no apiserver flag for this; what it set before goes.
- 2k8s-hub: the redirect, the listener on 127.0.0.1, the `kubelet` stream type, metrics per target class.
- metrics-server manifest (`ke/metrics-server`).
- `ke/tests`: live tests of exec, logs (follow), attach, port-forward and `kubectl top node`.
