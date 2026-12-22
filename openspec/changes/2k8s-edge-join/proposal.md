# Proposal

Stage S2 of `openspec/reference/2k8s-edge/README.md` (R9; decision D3). Needs S1.

## Why

An edge node runs the stock kubelet and containerd, and reaches the API through `2k8s-kube-api`. D3 compares
this with kubeadm, CRI-O and a k3s agent: the kubelet's own TLS bootstrap gives what kubeadm would, on any
cluster. This stage makes a host such a node, and takes it out again.

## What Changes

- **`deploy/node/join.sh`**, POSIX `sh`, makes a Linux host with systemd and containerd a node: it installs the
  upstream kubelet and `2k8s-kube-api` as systemd services, from binaries it is given. Kubernetes allows a kubelet that is
  up to three minor versions older than the apiserver, and none that is newer; nothing here checks it.
- **Join by kubelet TLS bootstrap**: a bootstrap kubeconfig with a token, pointing at `https://127.0.0.1:10550`; the
  kubelet sends its CSR through the tunnel; the cluster's kube-controller-manager approves it by RBAC and signs it; the
  kubelet rotates its certificate itself from then on. `2k8s-kube-api` uses that certificate for the tunnel.
- **Serving certificates of the kubelets**: `2k8s-hub` approves a request only for the node's own name and addresses.
- **Node identity**: node name = hostname override = one lower-case DNS label. The kubelet sets
  `capability.2you.io/edge-agent=2k8s-edge` and the labels that `join.sh` is given; `2k8s-hub` sets
  `node-role.kubernetes.io/edge`, which a kubelet may not.
- **The kubelet's config**, `deploy/node/kubelet-config.yaml`: port 10450 (D4), cluster DNS `169.254.20.10` on the node,
  `serverTLSBootstrap`, `containerLogMaxSize: 100Mi`, and for many nodes (D8) `nodeLeaseDurationSeconds: 120` and
  `nodeStatusReportFrequency: 5m`. After the join it comes from the cluster (S8).
- **Removal**: `join.sh reset` on the host, then the Node is deleted; the hubs close its tunnel, refuse its
  certificates and delete its CSRs.
- **What the cluster needs** is in `docs/requirements.md`, how to join a first node in `docs/install.md`.

## Capabilities

### New Capabilities

- `2k8s-edge/node-join`: how a 2k8s-edge node joins, its software and identity.

### Modified Capabilities

None.

## Impact

- `deploy/node`: `join.sh`, the systemd units, the kubelet's config, RBAC of bootstrap tokens and nodes.
- `cmd/2k8s-kube-api`: the commands `check` and `version`; `internal/controller/csr`, `internal/hub/remove.go`.
