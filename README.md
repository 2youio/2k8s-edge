# 2k8s-edge

[![test](https://github.com/2youio/2k8s-edge/actions/workflows/test.yaml/badge.svg?branch=main)](https://github.com/2youio/2k8s-edge/actions/workflows/test.yaml)
[![cluster](https://github.com/2youio/2k8s-edge/actions/workflows/cluster.yaml/badge.svg?branch=main)](https://github.com/2youio/2k8s-edge/actions/workflows/cluster.yaml)
[![conformance](https://github.com/2youio/2k8s-edge/actions/workflows/conformance.yaml/badge.svg?branch=main)](docs/conformance.md)

Kubernetes nodes at the edge, behind NAT and on unreliable links, that behave like any other node of
the cluster, also while they are disconnected.

**State: in development, not ready for production.** So far it has run only on test clusters, such as those that
[CI makes](tests/cluster/README.md): Kubernetes 1.34 to 1.37 with kubeadm and k3s, 1.34 with MicroK8s. What is
described here is built and tested there, unless it says otherwise; flags, formats and APIs still change.

## Goals

1. **Disconnected operation.** Without the core, an edge node keeps its pods running, restarts them,
   survives a reboot, and answers API reads from its own cache. A client gets what the apiserver last
   told it, or an error that says the apiserver cannot be reached. It never gets an empty list or a
   "not found" made up on the way. 2k8s-edge sets no time limit;
   [what expires](#how-long-a-node-can-stay-disconnected) in the cluster does.
2. **Edge nodes behind NAT.** The core needs no way to dial an edge node: no public address, no open port, no
   VPN. The node dials out to one TCP port of the core, and all that the core wants from it, such as `exec`,
   `logs` and `port-forward`, goes back through that connection.
3. **Full Kubernetes conformance.** An edge node runs the stock kubelet and containerd, and its pods
   use the ordinary Kubernetes API with their own credentials, in JSON or protobuf, with discovery and
   real watches. The measure is the upstream `[Conformance]` tests, run on edge nodes:
   [the results](docs/conformance.md), with the reason for each failure. They are the tests that
   [Sonobuoy](https://sonobuoy.io) runs, from the same upstream image, started by
   [our own runner](tests/conformance/README.md), which keeps the tests' pods on the edge nodes.
4. **Security.** An edge node stands where others can touch it, so taking one over must not give more
   than that node had. One exception so far: its certificate for its own pods is good for
   `kubernetes.default` anywhere in the cluster, [until it expires](docs/requirements.md#pods-that-use-the-api).
   - The apiserver authenticates and authorizes every client, kubelets included, as itself. Nothing
     on the core acts for the edge with rights of its own.
   - TLS runs from end to end. The tunnel carries it and cannot read it.
   - Edge nodes only dial out, and the core reaches nothing on them but the kubelet, which checks
     who is asking, and, if you turn it on, their pods.
   - A cached answer goes only to the identity it was given to, offline too.
   - Every component has the fewest rights it can work with, tested against the calls it makes, and
     binaries are installed only if they match the sums the cluster holds.
5. **Any conformant cluster.** The core is any Kubernetes that passes the conformance tests, in the
   cloud or on your own machines. Nothing depends on one distribution, and one
   manifest serves all. For now it needs the hosts of the control plane, so not a managed one.

And what follows from them:

- Edge nodes are upgraded and configured with ordinary Kubernetes objects (Node annotations, ConfigMaps, the `Site` CRD),
  without ssh. A failed upgrade goes back to the previous version. 2k8s-edge changes one node at a time when told to;
  which nodes, and in which order, is up to your rolling upgrade.
- No component on the core has a single replica. The aim is 1,000 edge nodes in a cluster, and up to
  10,000 if the control plane can carry them.

Not goals: device management and IoT protocols, a network between sites, a Kubernetes distribution, a rolling upgrade of its own.

## How it works

- **`2k8s-hub`** runs on the core nodes. Edge nodes connect to it with an outgoing WebSocket tunnel,
  through which they reach the apiserver; TLS to the apiserver is end to end. It also gives nodes
  their podCIDRs, keeps their pods through an outage and has the controller of `Site`.
- **`2k8s-kube-api`** runs on every edge node, under systemd. It is the node's local API endpoint
  and answers reads from a cache on disk while the node is offline. It is also the node's agent: it
  installs the kubelet and `2k8s-kube-api` versions and the kubelet config that the cluster asks
  for, and goes back to the previous ones when the new ones are not healthy.

Nodes are managed with the CRD `Site`, ConfigMaps for the kubelet's config and for the sums of the binaries, and labels and
annotations of the Node. A cluster with KubeEdge can [convert its nodes](deploy/kubeedge/README.md) one by one, and back.

Scripts for one node each do the rest, called by a pipeline, an installer or a loop: one with kubectl that [upgrades a
node](docs/releases.md#upgrading-a-node) through its agent, and one on the host that converts it from KubeEdge or back.

## Sites: Services stay local

A **site** is a group of edge nodes whose pods can reach each other, such as the machines in one shop, plant or data centre. It
can have one node or many. Different sites usually have no network between them, so a Service that sends a client to a pod in
another site fails. On a node in a site, clients therefore see only the endpoints in their own site:

```
Service web, with a pod on every node

  site a:  node a1   node a2        site b:  node b1
  a client on a1 or a2 gets         a client on b1 gets
  the pods on a1 and a2             the pod on b1
```

- **How:** `2k8s-kube-api` takes the endpoints of other sites out of every EndpointSlice it answers, in lists and watches.
  The node's kube-proxy and CoreDNS read them there, so ClusterIPs, NodePorts and the names of headless Services lead only to
  pods of the site. The stock components and the applications need no change.
- **Several nodes:** requests are spread over the Service's ready pods on all nodes of the site. When a node
  fails, the core marks its pods not ready, and the others get all requests; a site that is offline does not learn of it. With no
  pod of the Service in the site, it has no endpoints there, and no request goes to another site.
- **Offline:** the filter works on the node, from its cache, also after a reboot without the core. What does not work then is in
  [the next section](#how-long-a-node-can-stay-disconnected).
- **On the core** nothing is filtered: clients there see the endpoints of all sites.

A site is made first, as a `Site` object. It holds the site's settings, such as its range of pod addresses, and shows whether nodes can
join and how many are connected. A node is in the site by a label, best set when it joins:

```sh
kubectl apply -f - <<END
apiVersion: edge.2you.io/v1alpha1
kind: Site
metadata: {name: a}
END
kubectl wait --for=condition=Ready site/a
kubectl label node a1 a2 topology.2you.io/site=a
```

A new node whose `Site` is missing or not `Ready` starts no pods until it is; an event on the node says so. `2k8s-hub` gives each node the zone
of its site, and after a change has the zones of the endpoints corrected, usually within a minute. Restart the pods only of a KubeEdge node.
With Calico's IPAM `2k8s-hub` can also [make an `IPPool` for each site](docs/install.md#a-calico-ippool-for-each-site).

| Setting | Effect |
|---|---|
| node in no site | sees all endpoints, as in plain Kubernetes |
| `edge.2you.io/site-local` on a node, `true` or `false` | turns the filter on or off for that node; `true` without a site shows it only its own endpoints |
| `siteLocal: false` in a `Site` | turns it off for the site's nodes that have no such label |
| `service.2you.io/site-local: "false"` on a Service | all its endpoints are seen in every site |

What it is not:

- **Not a network.** The pods of a site's nodes must reach each other through your CNI. The simple one in
  `2k8s-edge-daemonsets.yaml` connects only pods of the same node.
- **Not a security boundary.** It hides endpoints, not Pods: a client with the rights can still list the pods of all sites, and
  can connect to their addresses where the network leads there. Use NetworkPolicies to forbid that.
- **Only EndpointSlices know the zone.** In the older Endpoints objects a client in a site sees only the pods on its own node.

[CI tests this](tests/cluster/README.md) with sites of one and of two nodes. More in [docs/install.md](docs/install.md#3-sites-if-you-need-them).

## How long a node can stay disconnected

As long as what it holds is valid. Counted from the moment the connection is lost:

| What expires | Lasts, with Kubernetes' defaults | Then |
|---|---|---|
| The kubelet's client certificate | 5 weeks at the least, up to a year: it is valid for a year and renewed after 70 to 90% of that | the node cannot reconnect by itself: it needs a new bootstrap token |
| The certificate for `kubernetes.default`, which the cluster signs for each node | the same | pods cannot open connections to the API, until the node has reconnected and got a new one |
| Default ServiceAccount tokens | about a year: the apiserver makes them valid for that long, and they are renewed every hour while online | the pod's API reads get `401` |
| Tokens with a lifetime or audience of their own | their own lifetime | as above, and the pod may not restart |
| Certificates and passwords your applications get from the cluster | their own lifetime | up to the application |

After a restart offline the node's pods have new addresses. The Services on that node follow them, but other
nodes learn the addresses only from the core: until they are connected again, the pods that restarted cannot
be reached from other nodes of the same site through a Service.

Nothing else counts time: cached objects do not expire while the node is offline, and pods are not
evicted unless a `Site` or a node label sets `autonomySeconds`. A cluster with a shorter
`--cluster-signing-duration`, or a provider that caps tokens, has shorter times.

## Writes while disconnected

They are refused, not queued, unless a preset says otherwise: a client gets `503` with `Retry-After` and must repeat the write once the node is connected. If it
creates an object that it knows exists, it gets `409`, as from the apiserver.

Some components write to the API when they start and fail without an answer, so they would not come back after a reboot offline.
For them there are **presets**: lists of annotations of the node and its pods. A write that changes nothing else is answered as done, but
is not stored, shown to anyone or sent later.

- **Off by default.** The sample config [offline-writes.yaml](deploy/node/offline-writes.yaml) has one preset, `calico`, with
  which a node with Calico starts again offline. [How to turn it on](deploy/node/README.md#calico-and-others-that-write-when-they-start), and
  [why it is safe](openspec/specs/2k8s-edge/offline-writes/spec.md#the-calico-preset).
- **Your own:** add a preset to the config and enable it, beside others if you like. It needs no new version of 2k8s-edge.
- **Only for some annotations:** the component must repeat the write until the core has it, or nobody may need the value. Any other
  value is lost, and nobody notices: [what would break](openspec/specs/2k8s-edge/offline-writes/spec.md#why-not-all-writes-are-answered-as-done).

A preset can also have writes of custom resources **kept on the node and delivered after the reconnect**, for objects that are the node's own. `calico-ipam` in the same
file is one: pods get addresses of Calico's own IPAM offline. [When that is safe](deploy/node/README.md#writes-that-are-kept-and-delivered-later).

## Compared with KubeEdge and OpenYurt

Both are mature CNCF projects in production use; 2k8s-edge is built and tested, but new and not yet in use. The table
compares 2k8s-edge as it is on `main` with the code of KubeEdge v1.23.1 and OpenYurt v1.7.0, read in December 2026.

| | 2k8s-edge | KubeEdge | OpenYurt |
|---|---|---|---|
| Kubelet | stock | a modified one inside `edgecore` | stock |
| Edge to core | tunnel of byte streams, TLS end to end to the apiserver | its own message protocol; `cloudcore` calls the apiserver for the edge | HTTPS from `YurtHub` on each node to the apiserver |
| Who connects, core or edge | the edge only: `2k8s-kube-api` on each node dials `2k8s-hub`, one TCP port, 10443; calls from the core go back through that tunnel | the edge only: `edgecore` on each node dials `cloudcore`, 10000 for messages (or QUIC, 10001), 10002 for certificates and [10004 for `cloudstream`](https://github.com/kubeedge/kubeedge/blob/v1.23.1/edge/pkg/edgestream/edgestream.go), which carries calls from the core | the edge: `YurtHub` on each node dials the apiserver. Calls from the core need Raven: a gateway node of each site behind NAT [dials the core's gateway](https://github.com/openyurtio/raven/blob/v0.4.4/pkg/networkengine/vpndriver/libreswan/libreswan.go), which needs a public address |
| Single multiplexed connection | yes: one WebSocket per node carries the API, `exec`, `logs`, `port-forward`, webhooks and all other calls to pods, as [separate streams](internal/tunnel/session.go) | no, two per node: one for messages, and one of `cloudstream` that multiplexes `exec`, `attach`, `logs` and metrics | no: `YurtHub`'s HTTP/2 to the apiserver, and Raven's proxy and VPN connections from the gateway node |
| API requests of edge pods | sent with the pod's own credentials | checked on the edge, then sent by `cloudcore`: as itself, or as the node | sent with the pod's own credentials; data a node pool shares is read by `YurtHub` |
| Whose tokens the edge API accepts | all that the apiserver accepts; offline, those it accepted before and any valid ServiceAccount token | with [`requireAuthorization`](https://github.com/kubeedge/kubeedge/blob/v1.23.1/pkg/features/features.go) only those of ServiceAccounts that [have a pod on this node](https://github.com/kubeedge/kubeedge/blob/v1.23.1/cloud/pkg/policycontroller/manager/reconcile.go); without it, the default, it does not check who asks | all that the apiserver accepts; offline it does not check them |
| Local cache | by identity, any client | one for the node, any client | by component; by default a list of system components, more by configuration |
| Offline: object not in the cache | `503` | `404`, and an empty list for a list | `404` |
| Offline: object that the apiserver said does not exist | `404`: the answer is cached, by identity; [Calico does not start without it](openspec/specs/2k8s-edge/disconnected-operation/spec.md#why-a-404-is-repeated-calico) | `404`, as for any object not in the cache | `404`, as for any object not in the cache |
| Offline: create of an object that exists | `409`, as from the apiserver, if the client has read the object before; [Calico does not start without it](openspec/specs/2k8s-edge/disconnected-operation/spec.md#why-a-create-is-answered-with-409-calico) | [`500`](https://github.com/kubeedge/kubeedge/blob/v1.23.1/edge/pkg/metamanager/metaserver/agent/agent.go), also if the object is in the cache | [`201`](https://github.com/openyurtio/openyurt/blob/v1.7.0/pkg/yurthub/proxy/local/local.go), as if created |
| Offline: other writes | refused with `503`. Those of only the annotations in a [preset](#writes-while-disconnected), such as Calico's, are answered as if done; those of a node's own custom resources in a preset are kept, shown, and delivered later | refused with `500` | creates are answered as if done, deletes refused with `403` |
| Protobuf from the edge API | yes | no, JSON and YAML | yes |
| Discovery offline | all groups, OpenAPI | what was asked before | a few fixed paths |
| Upstream conformance tests on edge nodes | all of them are run: 422 of 424 passed on Kubernetes 1.34 and 456 of 462 on 1.37, and all of them with `autonomySeconds: 300`; [full results](docs/conformance.md) | its CI runs a part, 222 of the 424 of 1.34: those of [six test packages](https://github.com/kubeedge/kubeedge/blob/v1.23.1/build/conformance/kubernetes/kube_conformance_test.go), without the serial ones and [a list of skips](https://github.com/kubeedge/kubeedge/blob/v1.23.1/build/conformance/kubernetes/edge_skip_case.yaml) | its CI has [tests of its own](https://github.com/openyurtio/openyurt/tree/v1.7.0/test/e2e) only. The one result found is of 2021: [27 failures](https://github.com/openyurtio/openyurt/issues/562) with 0.5.0 on Kubernetes 1.20, which passed with pods not going through `YurtHub`; [WebSocket support](https://github.com/openyurtio/openyurt/pull/673) followed, but no newer result |
| Clusters it joins | any conformant cluster with its own control plane hosts, so not yet a managed one | any conformant cluster | kubeadm and others, with `yurtadm` |
| `exec`, `attach` and `logs` behind NAT | yes, through a port of the edge kubelets that leads to the hub | yes, through `cloudstream` | yes, through Raven |
| `port-forward` behind NAT | yes, the same way | no: [`cloudstream`](https://github.com/kubeedge/kubeedge/blob/v1.23.1/cloud/pkg/cloudstream/streamserver.go) has no route for it | yes, through Raven |
| Webhooks and aggregated APIs in pods on edge nodes behind NAT | yes, through the hub, [once turned on](docs/requirements.md#from-the-core-to-pods-on-edge-nodes) | no: `cloudstream` carries only requests to the kubelet | not documented; Raven connects pods of different sites |
| Memory on an edge node, kubelet included [^mem] | 115 MB: kubelet 40, `2k8s-kube-api` 75 | 92 MB: `edgecore`, the kubelet is part of it | not measured |
| Memory on the core [^mem] | 69 MB: three `2k8s-hub`, for 2 edge nodes | 262 MB: `cloudcore` 196, its other pods 66, for 3 edge nodes | not measured |
| Also has | | device management, MQTT, edge-to-edge messaging | layer 3 network between sites, node pools, workload sets per pool |

[^mem]: One reading in December 2026, of 26.12.0-rc1 and of KubeEdge 1.22.1 with patches, in one small cluster: working set, on edge nodes
    of 8 GB with 5 to 9 pods, an hour after an upgrade. containerd is not in it. It does not say how memory grows with the cluster.

Choose **KubeEdge** for devices and very small nodes, **OpenYurt** for node pools and a network between
regions on an existing cluster. 2k8s-edge is for edge nodes that must look like plain Kubernetes to
everything that runs on them, and keep doing so without the core.

## Layout

| Path | |
|---|---|
| `api/` | CRD types and generated clients |
| `cmd/`, `internal/` | the two binaries |
| `deploy/` | CRDs, RBAC, the hub, joining a node, DaemonSets of the edge |
| `deploy/scripts/` | upgrades a node, with kubectl |
| `deploy/kubeedge/` | converts a node of KubeEdge, or back |
| `deploy/packages/` | the deb and the rpm of an edge node's files |
| `docs/requirements.md` | what 2k8s-edge needs of a cluster, its CNI and an edge node |
| `docs/install.md` | install on a cluster, the first edge node, removal |
| `docs/conformance.md` | results of the Kubernetes conformance tests on edge nodes |
| `docs/releases.md` | releases, and what a cluster needs of them |
| `hack/` | code generation and release builds |
| `tests/cluster/` | a test on a new cluster in Docker |

## Build and test

With the Go version in `go.mod` or newer:

```sh
go build ./cmd/...
go test -race ./...
```

These tests need no cluster; [tests/cluster](tests/cluster/README.md) makes one in Docker.
`hack/build.sh 0.0.0-dev` builds the static binaries for amd64 and arm64 into `dist/`, and `hack/package.sh 0.0.0-dev` the deb and rpm
of the edge nodes from them; `docker build
--platform linux/amd64 .` then makes the hub's image. After a change in `api/edge/v1alpha1`, run
`hack/codegen-api.sh`.

## Licence

Apache License 2.0, see [LICENSE](LICENSE).
