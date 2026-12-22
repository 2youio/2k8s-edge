# Converting the nodes of KubeEdge

> **About to change:** `EdgeNodeUpgrade` will be replaced by scripts for one node before the first release, see
> [the proposal](../../openspec/changes/2k8s-edge-node-scripts/proposal.md). This page describes what is built today.

`2k8s-hub` switches nodes from KubeEdge's `edgecore` to the upstream kubelet and `2k8s-kube-api`, and back, on
clusters with KubeEdge's CRDs and the RBAC of this directory. Elsewhere none of this runs. A node keeps its name,
labels, taints and site; its pods are made again, and it may get another podCIDR.

## The cluster, once

1. Install 2k8s-edge ([install.md](../../docs/install.md)) beside KubeEdge, and `2k8s-edge-kubeedge.yaml`: this
   directory's RBAC and admission policies. They let `2k8s-hub` make privileged Jobs, but only those described here,
   and delete and create Nodes, but only those of KubeEdge.
2. Put the build into the ConfigMap `edge-artifacts` ([releases.md](../../docs/releases.md)).
3. DaemonSets that a node needs for its network must tolerate the [taint for
   maintenance](../../docs/releases.md#upgrades-that-restart-containers), and run on nodes of both kinds: with
   `capability.2you.io/edge-agent: 2k8s-edge` in their node selector they start only after the switch.
4. Say what a joining node gets, in the ConfigMap `2k8s-edge/convert-settings`. An unknown key is an error.

| Key | Value, as in [join.sh](../node/README.md) |
|---|---|
| `image` | required: the line in the release's `2k8s-edge-convert-image.txt` |
| `hub-url` | required: `HUB_URL` |
| `node-labels`, `node-taints` | `NODE_LABELS` and `NODE_TAINTS`. Labels that the node has already stay as they are |
| `resolv-conf`, `pod-signer`, `https-proxy`, `no-proxy` | `RESOLV_CONF`, `POD_SIGNER`, `HTTPS_PROXY`, `NO_PROXY`. The proxy is for the downloads too |
| `renew-pod-cidrs` | `true` allows a new podCIDR, as below |
| `client-ca.crt` | the certificates of `CLIENT_CA`, if the cluster has another CA for clients |
| `releases-url` | a mirror of the releases, with a certificate that the hosts trust |

After the conversion a node takes `hub-url`, `pod-signer` and `releases-url` from the ConfigMap
[`node-settings`](../node/README.md#another-hub-address-signer-mirror-or-ca), if they are there: keep both the same.

The kubelet's config is that of the ConfigMap `kubelet-config`, as for every node.

## podCIDRs

If `2k8s-hub` gives podCIDRs, a converted node needs one of its `Site`'s range, or of `--default-pod-cidr`. That
of a KubeEdge node is often from kube-controller-manager, and nobody can change the podCIDR of a Node. So
`2k8s-hub` deletes the Node when its pods are gone, just before the Job, waits until `cloudcore` has forgotten it, and
creates it with a free podCIDR and all else it had. Without `renew-pod-cidrs: "true"` such a node is not converted.

- Set it only when kube-controller-manager runs with `--allocate-node-cidrs=false`. With podCIDRs outside of its
  `--cluster-cidr` it **does not start again** otherwise.
- The Node has another UID. Kubernetes makes the Lease and the CSINode again; other objects that a Node owns are
  deleted, and their controllers must make them again.
- The node keeps the new podCIDR when the conversion fails and after a revert. KubeEdge does not use it, but a CNI
  may. A second conversion leaves the Node as it is.

## Sites

KubeEdge knows a site as a `NodeGroup`, 2k8s-edge by the labels `topology.2you.io/site` and
`topology.kubernetes.io/zone`. While the cluster has a KubeEdge node, `2k8s-hub` keeps them the same: whichever
of the two you change, the other follows; if both changed, the site's label wins. Nodes of both kinds are in the
group, so all of a site see the same endpoints. `topologyEnabled` is set in every group with a site. A group that is
deleted while nodes are in its site is made again: take the label off the nodes. A node chosen by a group's
`matchLabels` cannot be moved by its site label; an event says so.

## Converting

```yaml
apiVersion: edge.2you.io/v1alpha1
kind: EdgeNodeUpgrade
metadata: {name: convert-1}
spec:
  mode: Convert
  build: "2027.01"
  versions: {kubelet: v1.34.2, kubeApi: 0.9.0}
  nodes: [edge-0001, edge-0002]   # or groups, with selectors
  concurrency: 2
```

For each node: cordon, drain, and take the pods of DaemonSets off with the taint for maintenance; then a Job on
the node switches it. When it is Ready with the new kubelet, the taint goes, the DaemonSets that were Ready
before must be so again, and after `settleTime` the node is uncordoned and the next one starts. A node that fails
stops its group.

The Job downloads the binaries, checks their sums, and tries the hub with a bootstrap token that expires with
`nodeTimeout`, all while `edgecore` still runs. Then a systemd unit on the host does the switch: the end of the Job's
pod does not stop it, and a pod that is started again waits for it. If another switch is still at work on the host, the Job
waits for that one first. If the node is not Ready in time, or the host reboots half way, the host runs `edgecore` again.
`nodeTimeout`, 20 minutes when unset and 10 at the least, includes the way back; raise it for slow links.

A selector had better not name a label that a switch changes, such as `capability.2you.io/edge-agent` or
`2you.io/version`: a node that is done would no longer be counted.

The message of the condition `Complete` says what each node in progress waits for, such as pods that do not leave, or a
Job whose pod the node has not started. `status.failed` has the reason of each node that failed.

| What a node waits for | Until it fails | It is then |
|---|---|---|
| its pods, and those of DaemonSets, to leave | `drainTimeout` for each | as before |
| something that the cluster refuses `2k8s-hub`: `status.blocked` says what, and since when | `nodeTimeout` since then, but not while its host switches | as before, or switched if only the end could not be noted, once `2k8s-hub` may write the Node |
| its new Node | `nodeTimeout` | as before, or without a Node until `cloudcore` lets `2k8s-hub` make it: `2k8s-hub` goes on |
| its switch | `nodeTimeout` | what its host runs: the old one, unless the host could not go back |
| the DaemonSets to be Ready again | `nodeTimeout` | switched, uncordoned |

A node that is not Ready, or whose zone is not yet that of its site, is in `status.pending` until it is.

`mode: Revert`, without `build` and `versions`, goes back, while `cloudcore` is there. It starts `edgecore` with the
files saved on the host; if the new node does not become Ready, 2k8s-edge stays.

## When KubeEdge can go

The ConfigMap `2k8s-edge/kubeedge-nodes` has `count`, the nodes that run `edgecore`, may go back to it or are being
switched, `nodes`, the first 100 of them, `noneSince`, when the count became 0, and `checked`. Without a `checked` of
the last 10 minutes nobody counts. From a count of 0 on, `2k8s-hub` leaves the `NodeGroup`s alone.

## Limits

- Every new `cloudcore` pod takes the next port from 10351 on, kept in ConfigMap `kubeedge/tunnelport`, and its iptables
  rules lead that port to it on the control plane's hosts. After about a hundred of them it would be one of `2k8s-hub`'s:
  10443 to 10450. Look at the ConfigMap before you install `2k8s-edge`, and now and then while KubeEdge is there.
- The host needs systemd, and containerd as `containerd.service`.
- With `cgroupDriver` in the kubelet's config, containerd must have the same. If it has not, the switch changes
  `SystemdCgroup` in its config and restarts it, and a revert or a failure gives the old config back. A host is
  refused, before anything is changed there, when containerd has containers of others too, such as Docker's, or when
  the setting is in an imported file or in a config of version 1. What you change in the config later stays
  after a revert.
- `/var/lib/2k8s-edge-convert` on the host keeps `edgecore`'s binary, unit, config and certificates for a revert, and
  containerd's config. Files that its config names elsewhere are not saved. When no revert is wanted any more,
  delete `saved` in it, and nothing else: the rest says which kubelet may start.
- A revert works as long as the certificate of `edgecore` is valid; nothing renews it meanwhile.
- After a reboot in the middle of a conversion, parts of the new node stay on the host until the next switch. If
  2k8s-edge's own DaemonSets had started, one is `/etc/cni/net.d/10-2k8s-edge.conflist`, which containerd would use:
  delete it if `/var/lib/2k8s-edge-convert/own-cni` exists.
- If 2k8s-edge's own DaemonSets run on KubeEdge's nodes too, but did not yet when a node was converted, delete their
  pods on that node after a revert.
- Do not delete an `EdgeNodeUpgrade` at work; set `spec.stop`. While a Node is made anew, only `status.renewing`
  of the `EdgeNodeUpgrade` has it, and that waits while `cloudcore` does not run, also after the node has failed: `Complete` stays `False`, and other
  `EdgeNodeUpgrade`s for its nodes are refused, until the Node is there. If
  `cloudcore` runs and its `ClusterObjectSync` `<node>.<UID of the old Node>` stays, delete that. A node that it has left cordoned or tainted, and that
  may still count for KubeEdge, is put right by the next one that covers it.
- A Node that is deleted and joins again after its conversion is an ordinary 2k8s-edge node: it has no revert.
- The image comes from a registry without credentials, or from those of the ServiceAccount `2k8s-edge-convert`.
