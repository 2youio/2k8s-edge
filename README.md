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
2. **Full Kubernetes conformance.** An edge node runs the stock kubelet and containerd, and its pods
   use the ordinary Kubernetes API with their own credentials, in JSON or protobuf, with discovery and
   real watches. The measure is the upstream `[Conformance]` tests, run on edge nodes:
   [the results](docs/conformance.md), with the reason for each failure.
3. **Security.** An edge node stands where others can touch it, so taking one over must not give more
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
4. **Any conformant cluster.** The core is any Kubernetes that passes the conformance tests, in the
   cloud or on your own machines. Nothing depends on one distribution, and one
   manifest serves all. For now it needs the hosts of the control plane, so not a managed one.

And what follows from them:

- Nodes are managed through the Kubernetes API, upgrades with rollback included. 2k8s-edge changes one node at a time when
  told to; which nodes, and in which order, is up to your rolling upgrade.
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

**About to change:** today a CRD `EdgeNodeUpgrade` and `2k8s-hub` walk over the nodes to upgrade or convert them. Before the first
release two scripts for one node each [replace them](openspec/changes/2k8s-edge-node-scripts/proposal.md): one with kubectl that
upgrades a node through its agent, one on the host that converts it from KubeEdge or back. A pipeline, an installer or a loop calls
them.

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

## Compared with KubeEdge and OpenYurt

Both are mature CNCF projects in production use; 2k8s-edge is built and tested, but new and not yet in use. The table
compares 2k8s-edge as it is on `main` with the code of KubeEdge v1.23.1 and OpenYurt v1.7.0, read in December 2026.

| | 2k8s-edge | KubeEdge | OpenYurt |
|---|---|---|---|
| Kubelet | stock | a modified one inside `edgecore` | stock |
| Edge to core | tunnel of byte streams, TLS end to end to the apiserver | its own message protocol; `cloudcore` calls the apiserver for the edge | HTTPS from `YurtHub` on each node to the apiserver |
| API requests of edge pods | sent with the pod's own credentials | checked on the edge, then sent by `cloudcore`: as itself, or as the node | sent with the pod's own credentials; data a node pool shares is read by `YurtHub` |
| Local cache | by identity, any client | one for the node, any client | by component; by default a list of system components, more by configuration |
| Offline: object not in the cache | `503` | `404`, and an empty list for a list | `404` |
| Offline: writes | refused with `503` | refused | creates are answered as if done, deletes refused |
| Protobuf from the edge API | yes | no, JSON and YAML | yes |
| Discovery offline | all groups, OpenAPI | what was asked before | a few fixed paths |
| Upstream conformance tests on edge nodes | all of them are run: 422 of 424 passed on Kubernetes 1.34 and 456 of 462 on 1.37, and all of them with `autonomySeconds: 300`; [full results](docs/conformance.md) | its CI runs a part, 222 of the 424 of 1.34: those of [six test packages](https://github.com/kubeedge/kubeedge/blob/v1.23.1/build/conformance/kubernetes/kube_conformance_test.go), without the serial ones and [a list of skips](https://github.com/kubeedge/kubeedge/blob/v1.23.1/build/conformance/kubernetes/edge_skip_case.yaml) | no such run found in its repository or documentation |
| Clusters it joins | any conformant cluster with its own control plane hosts, so not yet a managed one | any conformant cluster | kubeadm and others, with `yurtadm` |
| exec and logs behind NAT | yes, through a port of the edge kubelets that leads to the hub | yes, through `cloudstream` | yes, through Raven |
| Also has | | device management, MQTT, edge-to-edge messaging | layer 3 network between sites, node pools, workload sets per pool |

Choose **KubeEdge** for devices and very small nodes, **OpenYurt** for node pools and a network between
regions on an existing cluster. 2k8s-edge is for edge nodes that must look like plain Kubernetes to
everything that runs on them, and keep doing so without the core.

## Layout

| Path | |
|---|---|
| `api/` | CRD types and generated clients |
| `cmd/`, `internal/` | the two binaries |
| `deploy/` | CRDs, RBAC, the hub, joining a node, DaemonSets of the edge |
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
