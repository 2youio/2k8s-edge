# Installing 2k8s-edge on a cluster

First see [what it needs](requirements.md). A release has:

| File | |
|---|---|
| `2k8s-edge.yaml` | everything for the core, the same for every cluster |
| `2k8s-edge-daemonsets.yaml` | CNI config, kube-proxy and DNS of the edge nodes |
| `2k8s-edge-kubeedge.yaml` | only for a cluster [with nodes of KubeEdge](../deploy/kubeedge/README.md) |
| `2k8s-edge-deploy-<version>.tar.gz` | the sources of these, for kustomize, the files below, `node/`, with which a host joins, and the scripts that [upgrade a node](releases.md#upgrading-a-node) or [convert one from KubeEdge](../deploy/kubeedge/README.md) |
| `2k8s-kube-api-<version>-linux-<arch>` | the binary of the edge nodes; `SHA256SUMS` has its sum |
| `2k8s-edge-node_<version>_linux_<arch>.deb`, `.rpm` | that binary and `node/` [as a package](../deploy/node/README.md#with-the-package); `SHA256SUMS.packages` has the sums |

The kubelet is the upstream one, from `dl.k8s.io` or a release `kubelet-v<version>`.

## 1. The control plane

**kubeadm:** nothing.

**k3s**, on every server: its own egress selector knows only k3s agents, and has to be off.

```sh
install -d /etc/rancher/k3s/config.yaml.d
echo 'egress-selector-mode: disabled' >/etc/rancher/k3s/config.yaml.d/2k8s-edge.yaml
systemctl restart k3s
```

**MicroK8s**, on every control plane node: `microk8s enable rbac`, then these flags in
`/var/snap/microk8s/current/args/kube-apiserver`, in place of those of the same name, and
`snap restart microk8s.daemon-kubelite`:

```
--authorization-mode=RBAC,Node
--enable-admission-plugins=NodeRestriction
--enable-bootstrap-token-auth=true
```

It gives nodes no podCIDRs: see below.

**Another distribution:** see [what the control plane needs](requirements.md#control-plane). The hub runs on the
nodes with the label `node-role.kubernetes.io/control-plane` or `node.kubernetes.io/microk8s-controlplane`; each
host with an apiserver must have one of them.

## 2. The core

```sh
kubectl apply -f 2k8s-edge.yaml
kubectl -n 2k8s-edge create configmap 2k8s-hub-settings --from-literal=tunnel-names=edge.example.com
```

`tunnel-names` has the names and addresses, comma-separated, by which edge nodes reach the hubs: a
load balancer in front of port 10443 of the control plane's nodes, or such a node itself. After a change:
`kubectl -n 2k8s-edge rollout restart daemonset 2k8s-hub`.

The kubelets of all edge nodes have the port 10450, see [requirements.md](requirements.md#the-way-to-the-kubelets). If
your control plane's hosts dial that port elsewhere, choose another before the first node joins: `--kubelet-port` in both
containers of the DaemonSet, and `port` in the ConfigMap `kubelet-config`.
If kube-controller-manager gives no podCIDRs, set `--default-pod-cidr` or the ranges of `Site`s, or `--pod-cidrs=none` if
the edge nodes' CNI [needs none](requirements.md#control-plane).

**Webhooks, aggregated APIs and `kubectl proxy`** do not reach pods on edge nodes unless you turn it on, see
[requirements.md](requirements.md#from-the-core-to-pods-on-edge-nodes): add `--from-literal=pod-ranges=10.112.0.0/12`, with the
podCIDRs of your edge nodes, to the ConfigMap above, and restart the DaemonSet.

**Settings of your own** belong in a kustomization over the release's file. A change made only in the
cluster is lost when the next release is applied; for the kubelets' config that restarts every edge kubelet. Only
[`node-settings`](../deploy/node/README.md#another-hub-address-signer-mirror-or-ca) is empty in the release, so
`kubectl apply` keeps the keys that you set there.

```yaml
# kustomization.yaml; kubectl apply -k .
resources: [2k8s-edge.yaml]
patches:
  - target: {kind: DaemonSet, name: 2k8s-hub}
    patch: |
      - {op: add, path: /spec/template/spec/containers/0/args/-, value: --default-pod-cidr=10.200.0.0/16}
  - target: {kind: ConfigMap, name: kubelet-config}
    patch: |
      - op: replace
        path: /data/kubelet
        value: |
          # all of node/kubelet-config.yaml, with your changes
```

Keep the cluster's own DaemonSets off the edge: kube-proxy, the CNI, whatever is not made for it.
[keep-off-edge.yaml](../deploy/keep-off-edge.yaml) is a patch; if a DaemonSet has a node affinity already, add the
expression to it instead, as the patch replaces it.

```sh
kubectl -n kube-system patch daemonset kube-proxy --patch-file keep-off-edge.yaml
```

Then the edge's:

```sh
kubectl apply -f 2k8s-edge-daemonsets.yaml
```

They are simple on purpose: pods of one node reach each other, the outside, and Services whose pods
are on the same node. For sites of several nodes use a CNI that connects their pods, and leave out
`edge/cni.yaml`. The kube-proxy in it, 1.34, serves clusters of 1.34 to 1.37.

Look at what the hub found: see [requirements.md](requirements.md#control-plane).

## 3. Sites, if you need them

An edge node in no site sees all endpoints of a Service, as in plain Kubernetes. Where its pods cannot
reach those of other nodes, put it in a site: it then sees only the endpoints there. A site is a group of
nodes whose pods reach each other; with the CNI config of `2k8s-edge-daemonsets.yaml`, that is one node.
The label `edge.2you.io/site-local`, `true` or `false`, sets this for a node either way.

```sh
kubectl apply -f - <<END
apiVersion: edge.2you.io/v1alpha1
kind: Site
metadata: {name: site-1}
spec: {}
END
kubectl wait --for=condition=Ready site/site-1
```

Make the `Site` before its nodes join. A new node with a site keeps the taint `edge.2you.io/pod-cidr-pending`, and so starts no pods of the pod
network, until its `Site` is there and `Ready`; after a minute the event `SiteNotReady` on the node says what is missing. If a `Site`
is not `Ready`, `kubectl get sites` shows the reason and `kubectl describe site site-1` the whole message. Nodes that have started once
are not held up again.

A node has its site in the label `topology.2you.io/site`, best set when it joins. `2k8s-hub` gives it a zone of the same name,
`topology.kubernetes.io/zone`, whatever zone it had. Kubernetes writes the zone into the endpoints
of a pod when it starts, and does not correct it soon if it changes. `2k8s-hub` has it do so, by the annotation
`edge.2you.io/zones-refreshed` on the Services; if that does not help for 10 minutes, the node gets the event `EndpointZonesOutdated`.
It does not do this for KubeEdge nodes: after a change, restart the pods of such a node. No core node may have a zone with the name of a site.

A Service with the label `service.2you.io/site-local: "false"` keeps all its endpoints. `kubernetes.default` leads
to the node's own `2k8s-kube-api` in any case, see [requirements.md](requirements.md#pods-that-use-the-api).

A deleted `Site` stays until none of its nodes is left: `kubectl describe site` names them.

### A Calico IPPool for each site

Only for edge nodes whose addresses come from Calico's own IPAM, see [Calico](../openspec/reference/calico/README.md#with-calico-ipam). `2k8s-hub` can
make the `IPPool` of each `Site`, and keep, put back and delete it with the `Site`. Turn it on once all hubs have this version, and delete the `Site`s that you do not need first:

```sh
kubectl apply -f 2k8s-edge-calico.yaml # the rights for it
kubectl apply -f - <<END
apiVersion: v1
kind: ConfigMap
metadata: {name: site-settings, namespace: 2k8s-edge}
data:
  sites: |
    pools: calico
    podCIDR: 10.64.0.0/10
    reservedCIDRs: [10.64.0.0/20]
    ipPool: {vxlanMode: Always, natOutgoing: true}
END
```

| Field | Meaning | If not set |
|---|---|---|
| `pools` | `calico`: make an `IPPool` for each `Site` | none is made |
| `podCIDR` | the ranges of all sites are in this one. Choose one that no site uses for something else: the hub cannot see the networks there | each `Site` needs its own `podCIDR` |
| `reservedCIDRs` | parts of it that no site gets | none |
| `podCIDRMaskSize` | the size of the range that the hub chooses for a `Site` without `podCIDR` | 20 |
| `nodeCIDRMaskSize` | the `blockSize` of the pools, 20 to 30: what a node takes of the range at a time | 26 |
| `ipPool` | further fields of each pool: `vxlanMode`, `ipipMode`, `natOutgoing`, `disableBGPExport`. A change goes to the pools that are there, too, and can cut off their nodes for a time | `Never` for the modes; the others are left alone |

The hub uses a change within a minute. A `Site` can have its own `podCIDR`, `podCIDRMaskSize` and `nodeCIDRMaskSize`. Its range and its block size cannot be
changed once it has its pool, so choose the block size before the first site:

| `nodeCIDRMaskSize` | Addresses in a block | Blocks in a /20 |
|---|---|---|
| 26 | 64 | 64 |
| 25 | 128 | 32 |

A node that is offline cannot take another block. So with 26 it has 64 addresses then, its tunnel address included; for the kubelet's default of 110 pods
take 25.

- **No range overlaps another**: not those of other `IPPool`s and `Site`s, `--default-pod-cidr`, or the podCIDRs and addresses of nodes. Else the `Site` is not `Ready` and names what is in the way.
- **podCIDRs** then come only from `--default-pod-cidr`, never from the range of a `Site`; with `--pod-cidrs=none` there are none.
- **A pool that you have made by hand** is taken over if its `cidr` is the `podCIDR` of the `Site`, and `blockSize`, `nodeSelector` (`topology.2you.io/site == 'site-1'`), the modes and `allowedUses`
  are what the hub would set. Until it is taken over, `podCIDR` and `nodeCIDRMaskSize` of the `Site` can still be put right. It keeps its name, and no pod loses its address. If something differs, the `Site` says what, and the pool stays as it is.
- **To turn it off** delete the ConfigMap. The pools stay as they are, and new nodes can still join their sites. The pool of a site goes with its `Site`, also then.

## 4. The first edge node

The values that are the same for every node:

```sh
kubectl -n kube-system get configmap kube-root-ca.crt -o 'jsonpath={.data.ca\.crt}' >cluster-ca.crt
kubectl -n kube-system get configmap extension-apiserver-authentication -o 'jsonpath={.data.client-ca-file}' >client-ca.crt
kubectl -n 2k8s-edge get configmap 2k8s-hub-ca -o 'jsonpath={.data.ca\.crt}' >hub-ca.crt
```

A token for one hour. Whoever has it can join as any node name, so make one for each node and do not keep it:

```sh
id=$(openssl rand -hex 3) secret=$(openssl rand -hex 8)
end=$(date -u -d '+1 hour' +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -v+1H +%Y-%m-%dT%H:%M:%SZ)
kubectl apply -f - <<END
apiVersion: v1
kind: Secret
metadata: {namespace: kube-system, name: bootstrap-token-$id}
type: bootstrap.kubernetes.io/token
stringData:
  token-id: "$id"
  token-secret: "$secret"
  usage-bootstrap-authentication: "true"
  auth-extra-groups: system:bootstrappers:2k8s-edge
  expiration: "${end:?}"
END
(umask 077 && echo "$id.$secret" >token)
```

Copy these files, `node/` of the archive and the two binaries to the host, and there, as root:

```sh
./join.sh NODE_NAME=edge-1 HUB_URL=wss://edge.example.com:10443/tunnel HUB_CA=hub-ca.crt \
    CLUSTER_CA=cluster-ca.crt CLIENT_CA=client-ca.crt \
    KUBELET=kubelet KUBE_API=2k8s-kube-api TOKEN_FILE=token
```

For a node in a site add `NODE_LABELS=topology.2you.io/site=site-1`. The [`Site`](#3-sites-if-you-need-them) must be there.

[deploy/node/README.md](../deploy/node/README.md) has all values. The node is `Ready` once it has the
CNI config, its `Site`, if it is in one, and, unless the hubs run with `--pod-cidrs=none`, a podCIDR; it has the taint `node-role.kubernetes.io/edge:NoSchedule`, which its pods must tolerate.
No two edge nodes may have the same `InternalIP`, see [requirements.md](requirements.md#two-nodes-with-one-address).

## Removal

A node: `join.sh reset` on the host, then `kubectl delete node <name>`. Then delete
`/etc/cni/net.d/10-2k8s-edge.conflist` on the host and reboot it: the CNI's network interfaces and rules go with that.

2k8s-edge, after the last node. First the `Site`s, while there is a hub: it lets them go, with their pools.

```sh
kubectl delete sites --all
kubectl delete --ignore-not-found -f 2k8s-edge-daemonsets.yaml -f 2k8s-edge.yaml
```

Add `-f 2k8s-edge-calico.yaml` if you have applied it.
This deletes the CRD, and the hubs' CAs. Without a hub a `Site` stays: take the finalizer `edge.2you.io/site` off it. The redirect is gone with the hub's
pods. Remove the affinity from the cluster's DaemonSets or leave it: it matches no node.
