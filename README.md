# 2k8s-edge

Runs Kubernetes nodes at the edge, behind NAT and on unreliable links, with the stock kubelet and
containerd.

**State: in development, not ready for production.** It has not run on a real cluster yet, and
flags, formats and APIs still change.

- **`2k8s-hub`** runs on the core nodes. Edge nodes connect to it with an outgoing WebSocket tunnel,
  through which they reach the apiserver; TLS to the apiserver is end to end. It also has the
  controllers of `EdgeNodeUpgrade` and `Site`.
- **`2k8s-kube-api`** runs on every edge node, under systemd. It is the node's local API endpoint
  and answers reads from a cache on disk while the node is offline. It is also the node's agent: it
  installs the kubelet and `2k8s-kube-api` versions and the kubelet config that the cluster asks
  for, and goes back to the previous ones when the new ones are not healthy.

Nodes are managed through the Kubernetes API only: with the CRDs in `deploy/crds`, a ConfigMap for
the kubelet's config, and node labels.

## Layout

| Path | |
|---|---|
| `api/` | CRD types and generated clients |
| `cmd/`, `internal/` | the two binaries |
| `deploy/` | CRDs, RBAC, the hub's DaemonSet, a FlowSchema |
| `docs/releases.md` | releases, and what a cluster needs of them |
| `hack/` | code generation and release builds |

## Build and test

With the Go version in `go.mod` or newer:

```sh
go build ./cmd/...
go test -race ./...
```

The tests need no cluster. `hack/build.sh 0.0.0-dev` builds the static binaries for amd64 and arm64
into `dist/`; `docker build --platform linux/amd64 .` then makes the hub's image. After a
change in `api/edge/v1alpha1`, run `hack/codegen-api.sh`.

## Licence

Apache License 2.0, see [LICENSE](LICENSE).
