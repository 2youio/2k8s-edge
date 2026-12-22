# Joining an edge node

`join.sh` makes a host a node: containerd (not installed by it), the upstream kubelet, and
`2k8s-kube-api`, through which the kubelet reaches the apiserver.

## The cluster, once

- kube-apiserver: `--enable-bootstrap-token-auth`, `--authorization-mode=Node,RBAC`, and the admission
  plugin `NodeRestriction`. kube-controller-manager: the cluster's signing certificate and key, and
  `--node-monitor-grace-period=180s`.
- The namespace `2k8s-edge`, then `deploy/crds`, `deploy/hub`, `deploy/node/rbac.yaml` and
  `deploy/node/bootstrap-rbac.yaml`. In the DaemonSet set the image, and `--tunnel-names` to the
  names and addresses in the edges' `HUB_URL`, and that of `--kubelet-proxy-listen` if it is used.
- The ConfigMap `2k8s-edge/kubelet-config`, with `kubelet-config.yaml` under the key `kubelet`.

The hubs make their CAs themselves, in the Secrets `2k8s-hub-ca` and `2k8s-kube-api-ca`, and publish
the certificates in ConfigMaps of the same names, key `ca.crt`. Do not delete these Secrets: the
edges trust no other hub CA, and go on for years with certificates of the old `2k8s-kube-api-ca`.
Pods that use `https://127.0.0.1:10550` trust `2k8s-kube-api-ca`; `--kube-api-ca-namespaces` copies
it to their namespaces, where the hub needs the ClusterRole `2k8s-hub-ca-publisher`.

## Each node

1. Create a bootstrap token: a Secret `kube-system/bootstrap-token-<id>` of type
   `bootstrap.kubernetes.io/token` with `usage-bootstrap-authentication: "true"`,
   `auth-extra-groups: system:bootstrappers:2k8s-edge` and an `expiration` in at most 1 hour.
2. Copy this directory, the two binaries, the cluster's CA certificate and `ca.crt` of the ConfigMap
   `2k8s-hub-ca` to the host. containerd must run, with the systemd cgroup driver.
3. Run `join.sh` as root, with values as arguments or in a file (`-f`):

| Key | Value |
|---|---|
| `NODE_NAME` | the node's name, one lower-case DNS label |
| `HUB_URL` | `wss://<host>:<port>/tunnel` |
| `HUB_CA` | the hubs' CA |
| `CLUSTER_CA` | the CA of the apiserver's certificate |
| `CLIENT_CA` | the CA of client certificates, if the cluster has another for them; default `CLUSTER_CA` |
| `KUBELET`, `KUBE_API` | the binaries; they tell their versions themselves |
| `TOKEN_FILE` | the file with the token, or `-` for stdin; not needed once the node has joined |
| `NODE_LABELS` | more labels, `a=b,c=d`; not those that a kubelet may not set |
| `NODE_TAINTS` | taints beside `edge.2you.io/pod-cidr-pending`; default `node-role.kubernetes.io/edge:NoSchedule` |
| `KUBELET_CONFIG` | the first config; default `kubelet-config.yaml` |
| `RESOLV_CONF` | the pods' upstream resolvers; default: the host's |
| `HTTPS_PROXY`, `NO_PROXY` | for the tunnel |

It checks that the hub accepts the token before it starts anything, and deletes the token once the
node has joined. If the kubelet does not make its Node within 9 minutes after it got its
certificate, the hub closes the tunnel: then reset the host, and join it with a new token. Labels
and taints count only when the Node is created.

A node that was offline until its kubelet's certificate expired comes back the same way, with a new
token and no reset: it keeps its name and its pods.

## Removing one

Run `join.sh reset` on the host, then delete the Node: the hub deletes its certificate requests,
closes its tunnel, and refuses the certificates it had. For a host that is lost, delete the Node.
A host that was not reset stays out; after a reset it can join again with a new token. One gap: if
a node of the same name joins within 10 minutes, a hub that starts later, or hears of the removal
only after that, takes the certificates that the old host got in those minutes.
