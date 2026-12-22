# Joining an edge node

`join.sh` makes a host a node: containerd (not installed by it), the upstream kubelet, and
`2k8s-kube-api`, through which the kubelet reaches the apiserver.

## The cluster, once

- The flags of its control plane, see [requirements.md](../../docs/requirements.md#control-plane).
- 2k8s-edge itself, see [install.md](../../docs/install.md). It includes this directory's RBAC and the ConfigMap
  `2k8s-edge/kubelet-config`, with `kubelet-config.yaml` under the key `kubelet`.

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
| `POD_SIGNER` | the signer of the certificate that pods get for `kubernetes.default`, if `--pod-signer` of `2k8s-hub` is set |
| `HTTPS_PROXY`, `NO_PROXY` | for the tunnel |

It checks that the hub accepts the token before it starts anything, and deletes the token once the
node has joined. If the kubelet does not make its Node within 9 minutes after it got its
certificate, the hub closes the tunnel: then reset the host, and join it with a new token. Labels
and taints count only when the Node is created.

A node that was offline until its kubelet's certificate expired comes back the same way, with a new
token and no reset: it keeps its name and its pods.

## With the package

Each release has a deb and an rpm, `2k8s-edge-node`, with `join.sh` and what it needs but the kubelet, for Ubuntu 22.04, Debian 12 and
Fedora 43 or newer. Installing it starts nothing:

```sh
sudo apt install ./2k8s-edge-node_<version>_linux_amd64.deb   # or: sudo dnf install ./2k8s-edge-node_<version>_linux_amd64.rpm
sudo 2k8s-edge-node join KUBELET=./kubelet-v<version>-linux-amd64 NODE_NAME=... HUB_URL=... HUB_CA=... CLUSTER_CA=... TOKEN_FILE=...
sudo 2k8s-edge-node reset
```

- It needs containerd, from the distribution or `containerd.io` of Docker's repository, with the systemd cgroup driver.
- **A joined node gets its versions from the cluster, not from the package.** The join copies the files to `/opt/2k8s-edge`. An
  upgrade of the package changes only what the next join on a new host installs, and its removal leaves the node running:
  run `2k8s-edge-node reset` first to take the host out.

## The units later on

After an upgrade of `2k8s-kube-api` the node agent installs the units of that release, and restarts what they start. If the node
does not work with them, it goes back to the units and the binaries of before, and says so in the condition
`EdgeSoftwareCurrent`. It also replaces a unit that was edited; if that fails, the edited one comes back, and the agent tries
again after 6 hours, then after 12 and so on; each try restarts both. So put changes into drop-ins, which stay. A drop-in with its own `ExecStart=` keeps the flags of a
release away; the condition names it.

## Removing one

Run `join.sh reset` on the host, from this directory or from `/opt/2k8s-edge/share`, where the node agent
keeps that of its release, then delete the Node: the hub deletes its certificate requests,
closes its tunnel, and refuses the certificates it had. For a host that is lost, delete the Node.
`join.sh reset --keep-pods` is for another kubelet that takes the host over: pods and their volumes stay.
A host that was not reset stays out; after a reset it can join again with a new token. One gap: if
a node of the same name joins within 10 minutes, a hub that starts later, or hears of the removal
only after that, takes the certificates that the old host got in those minutes.
