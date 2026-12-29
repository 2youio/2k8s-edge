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
| `NODE_TAINTS` | taints beside `edge.2you.io/pod-cidr-pending`, which `2k8s-hub` takes off once the node has a podCIDR, or at once with `--pod-cidrs=none`; default `node-role.kubernetes.io/edge:NoSchedule` |
| `KUBELET_CONFIG` | the first config; default `kubelet-config.yaml` |
| `RESOLV_CONF` | the pods' upstream resolvers; default: the host's |
| `POD_SIGNER` | the signer of the certificate that pods get for `kubernetes.default`, if `--pod-signer` of `2k8s-hub` is set |
| `RELEASES_URL` | a [mirror of the releases](../../docs/releases.md#how-nodes-download) |
| `OFFLINE_WRITES` | a file like [offline-writes.yaml](offline-writes.yaml), if the node has Calico or another component that writes when it starts, see [below](#calico-and-others-that-write-when-they-start). Without it a node that has joined keeps the one it has |
| `HTTPS_PROXY`, `NO_PROXY` | for the tunnel and the downloads |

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

After an upgrade of `2k8s-kube-api` the node agent installs the units of that release, and restarts what they start. If the
node does not work with them, it goes back to the units and the binaries of before, and says so in the condition
`EdgeSoftwareCurrent`. It also replaces a unit that was edited; if that fails, the edited one comes back, and the agent
tries again after 6 hours, then after 12 and so on; each try restarts both. So put changes into drop-ins, which stay. A
drop-in with its own `ExecStart=` keeps the flags of a release away; the condition names it.

`2k8s-kube-api` tries to stay below 400 MiB of memory (`GOMEMLIMIT`), and may take 768 (`MemoryMax=`), which is enough for the usual
DaemonSets in a cluster of 20 000 Services. A drop-in raises both. Its `cache.db` in `/var/lib/2k8s-kube-api` takes about 15 KiB of disk for
each Service that kube-proxy and CoreDNS read.

## Calico, and others that write when they start

calico-node and Calico's CNI plugin write to the API when they start, and fail without an answer. So that a node with
Calico starts again during an outage, give all nodes the config [offline-writes.yaml](offline-writes.yaml), before the outage:

```sh
kubectl -n 2k8s-edge patch configmap node-settings --type merge \
    -p "$(kubectl create configmap x --from-file=offline-writes=offline-writes.yaml --dry-run=client -o json | jq '{data}')"
```

It has the preset `calico`: the annotations that Calico writes to the node and its pods. While the core is out of reach,
`2k8s-kube-api` answers writes of nothing but these as done, though nobody gets them. The spec says
[why that is safe](../../openspec/specs/2k8s-edge/offline-writes/spec.md#the-calico-preset). Pods need addresses from the
node's podCIDR (`host-local` with `usePodCidr`) or [the preset `calico-ipam`](#writes-that-are-kept-and-delivered-later), and calico-node must not use Typha.

For another component add a preset of your own to the file, and its name to `enabled`; this needs no new version. **An annotation
is safe there only if its writer repeats the write until the core has it, or if nobody needs the value. Any other is lost:**
nobody notices, and the writer believes that it is done.

### Writes that are kept and delivered later

A preset can also name resources in `localWrites`. Offline writes of the node's own objects then succeed, are on the node's disk, are shown to
the clients there, and go to the core after the reconnect. The preset `calico-ipam` is of this kind: with it, pods get addresses
of Calico's own IPAM during an outage. It is not enabled, because it needs settings for the whole cluster:
`strictAffinity`, and either `maxBlocksPerHost: 1` or a `leakGracePeriod` longer than the longest outage, 720h recommended. See
[its setup](../../openspec/reference/calico/README.md#with-calico-ipam). Leave `calico` enabled beside it.

```yaml
enabled: [my-operator]
presets:
  my-operator:
    localWrites:
      - resource: nodestates.example.com # a custom resource, as <plural>.<group>
        verbs: [update] # create, update (also patches), delete
        owned: {field: spec.nodeName, value: "{node}"} # or {createdHere: true}
        ifLost: restart the agent on the node # optional: what the condition below advises
    refreshLists: [nodepools.example.com] # optional, custom resources too
```

- **When a resource is safe there:** nobody else needs the write before the reconnect, **and** whatever others change in the object meanwhile may be
  overwritten. `2k8s-kube-api` cannot check that. A Lease of a leader election is not safe: another replica takes the lead meanwhile, and both
  would lead. Secrets and resources of built-in APIs are refused.
- **`createdHere`** is for objects whose names no other node uses: a get of an unknown one gets `404` offline.
- **After an outage the node's content counts,** also for objects that were only changed on the core. Nothing is written if the core's object is gone, is
  another one, or is no longer the node's.
- **With the writer's credentials:** a client whose write of the resource the apiserver has never accepted gets `503` offline. After a restart of
  `2k8s-kube-api` the delivery waits for the next request of the writer, or of another client that writes the resource: such clients must be trusted alike.
- **`refreshLists`** is for what the client lists and writes itself, but only online: after each such write its stored lists of the resource are read again, before it gets
  the answer. So an outage right after the write finds them as new as the write. If that fails, within 5 seconds, they stay as they were, or go if the client
  may not list any more.
- **All nodes first need a version that knows `localWrites` and `refreshLists`.** An older one refuses the whole file, keeps the one it has, and says so in `EdgeSoftwareCurrent`.
- The records are in `/var/lib/2k8s-kube-api/local-writes.db`. Do not delete it: it is the only place that has them. If one is lost while something was undelivered, that is
  reported, and such writes get `503` offline until you clear it. Do not delete `cache.db` beside it either. If an older version ran in between, or
  `cache.db` is lost, the node does not trust the records either: it reports what was not delivered, and reads the objects online first.

What could not be delivered is in the Node's condition `EdgeLocalWritesDelivered`, which is `False` then and says what to do; so is what waits longer than 5 minutes
with the tunnel up. Once it is done, clear it with the command that the condition has:

```sh
kubectl annotate --overwrite node <name> edge.2you.io/local-writes-cleared=<number>
```

The object itself is in the log of `2k8s-kube-api`, once. The metrics `edge_kube_api_local_writes_undelivered` and
`edge_kube_api_local_writes_set_aside` count both, by `resource`. A node that never had such a case has no condition.

## Another hub address, signer, mirror or CA

The node agent also takes these from the cluster, on all nodes at once:

| From | For |
|---|---|
| ConfigMap `2k8s-edge/node-settings`: `hub-url`, `pod-signer`, `releases-url`; `offline-writes`, the file itself | `HUB_URL`, `POD_SIGNER`, `RELEASES_URL`; `OFFLINE_WRITES` of the join |
| ConfigMap `2k8s-edge/2k8s-hub-ca`, which the hubs keep | `HUB_CA` |
| ConfigMap `2k8s-edge/kube-root-ca.crt`, which kube-controller-manager keeps | `CLUSTER_CA` |
| ConfigMap `kube-system/extension-apiserver-authentication`, which the apiserver keeps | `CLIENT_CA` |

```sh
kubectl -n 2k8s-edge patch configmap node-settings --type merge -p '{"data":{"hub-url":"wss://new.example.com:10443/tunnel"}}'
```

- **Tried first:** whether a hub with the hubs' CA takes this node at the address, whether the apiserver's certificate is of
  the cluster's CA, and whether the kubelet's own is of the CA of clients. What fails is not applied: `EdgeSoftwareCurrent`
  says why, and the node tries it again every 2 minutes. The rest is applied.
- **Then** `2k8s-kube-api` restarts, which ends the node's `exec` and `logs -f`; so it does when the hubs renew their CA. If
  the node then does not reach the apiserver, all go back, and it tries again after 6 hours, then 12 and so on, or once
  something in the cluster's settings changes. While the cluster's manifests do not let nodes read all of these ConfigMaps, only
  after that time.
- **A missing key** changes nothing: to take a value back, set the old one, or `""` for the default of the last three.
- **`pod-signer`** must be the `--pod-signer` of `2k8s-hub`, and nothing tries it. It counts from the next certificate
  on: a wrong one shows only when pods no longer trust the API, as the present certificate has expired.
- **`offline-writes`** is only checked for mistakes. A node with 26.12.0-rc3 or older ignores it.
- **The CA of clients** must also be that of the apiserver's `--kubelet-client-certificate`, else `exec`, `logs` and webhooks
  to kubelets end. kubeadm, k3s and MicroK8s have it so.

**A node learns of a change only while it is connected.** So the old and the new must both work until all nodes have the new:

1. Hub address: let both lead to the hubs, with both names in [`tunnel-names`](../../docs/install.md#2-the-core), and restart the
   hubs. CA of the cluster or of clients: publish the old and the new one together, with the control plane still on the
   old certificates.
2. Wait until every node has the same new value here, and `EdgeSoftwareCurrent` is `True`. CAs are read once an hour, and
   soon after each change of `node-settings`. A node with an old value, or none, has not all that the cluster has.
   ```sh
   kubectl get nodes -l capability.2you.io/edge-agent=2k8s-edge -o 'custom-columns=NAME:.metadata.name,SETTINGS:.metadata.annotations.edge\.2you\.io/settings'
   ```
3. Change what new nodes join with: the values of your installer, and those for the conversion of
   [KubeEdge nodes](../kubeedge/README.md).
4. Take the old one away.

A node that was offline all that time does not come back by itself: run `join.sh` on it again with the new values. The hubs'
own CA is renewed with the same key and needs none of this; still do not delete its Secret.

## Removing one

Run `join.sh reset` on the host, from this directory or from `/opt/2k8s-edge/share`, where the node agent
keeps that of its release, then delete the Node: the hub deletes its certificate requests,
closes its tunnel, and refuses the certificates it had. The host gets its own containerd back, if an upgrade
had given it another. For a host that is lost, delete the Node.
`join.sh reset --keep-pods` is for another kubelet that takes the host over: pods and their volumes stay.
Pods that a containerd of an upgrade had started are started again when the host's own one restarts for the first time after that.
A host that was not reset stays out; after a reset it can join again with a new token. One gap: if
a node of the same name joins within 10 minutes, a hub that starts later, or hears of the removal
only after that, takes the certificates that the old host got in those minutes.
