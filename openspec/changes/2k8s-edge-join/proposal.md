# Proposal

Stage S2 of `openspec/reference/2k8s-edge/README.md` (R9; decision D3). Needs S1.

## Why

An edge node of 2k8s-edge runs the stock kubelet and containerd, not edgecore's embedded edged,
and reaches the API through `2k8s-kube-api`. D3 compares this with kubeadm, CRI-O and a k3s
agent: the stock kubelet with kubelet TLS bootstrap gives what kubeadm would, without a fake
kubeadm control plane on MicroK8s. This stage joins such nodes, online only, on dev clusters built from a 2k8s-edge branch.

## What Changes

- **The edge node installer** of a 2k8s-edge build installs only 2k8s-edge (D11): no KubeEdge
  option, no per-node choice. A KubeEdge cluster gets there by S9's upgrade. It installs containerd (as today), the kubelet
  of the cluster's MicroK8s minor version, and `2k8s-kube-api`, all as systemd services.
- **Join by kubelet TLS bootstrap**: the installer writes a bootstrap kubeconfig with a bootstrap
  token of 1 hour, pointing at `https://127.0.0.1:10550`; the kubelet sends its CSR through the
  tunnel; kube-controller-manager signs it; the kubelet rotates its certificate itself from then
  on. `2k8s-kube-api` uses that certificate for the tunnel.
- **Node identity**: node name = hostname override = the name the provisioning API assigns
  (`edge-NNNN`); labels `node-role.kubernetes.io/edge`, `capability.2you.io/edge-agent=2k8s-edge`
  and the labels the installer sets today.
- **The kubelet config** as edged's today: cluster DNS `169.254.20.10`, `resolvConf`,
  `containerLogMaxSize` ≥ 100Mi, `serverTLSBootstrap: true` for its serving certificate,
  and, for 10 000 nodes on k8s-dqlite (D8), `nodeLeaseDurationSeconds: 120` (a renewal every
  30 s) and `nodeStatusReportFrequency: 5m`, with kube-controller-manager's
  `--node-monitor-grace-period` raised to 180 s to match [?: core nodes get the same grace].
- **Site-local DaemonSets** (calico-node-edge, coredns-edge, kube-proxy-edge-nftables, alloy-edge,
  edge Prometheus, gobgp) run on the node unchanged: they read `127.0.0.1:10550`, now
  `2k8s-kube-api`. While S4 is not in, it passes everything through, so they work online only.
- **Tekton / Jenkins**: the edge-node pipelines and `install-edge-node` run the 2k8s-edge join;
  the bootstrap token is created per join by the pipeline, kept off xtrace as the KubeEdge token
  is. After the join, the node is managed through the API only (S8).
- **Node removal** removes the node object and its CSRs, and closes its tunnel.

## Capabilities

### New Capabilities

- `2k8s-edge/node-join`: how a 2k8s-edge node joins, its software and identity.

### Modified Capabilities

None: until S9 only dev clusters built from a 2k8s-edge branch have such nodes; S9 changes `edge-node/*` and `site-local/node-install`.

## Impact

- `ke/install/2k8s-edge-node-install.sh` (a new agent branch, POSIX `sh` for new code), kubelet
  and `2k8s-kube-api` packaging in `ke/build/build.sh`.
- Core installer: bootstrap-token RBAC (`system:node-bootstrapper`, CSR auto-approval of
  `system:bootstrappers` and `system:nodes` renewals), serving-CSR approval for edge nodes.
- `backend/tekton` edge-node tasks, `jenkins/pipelines` edge-node jobs: the agent parameter.
- Provisioning API: none in this stage; the agent becomes a node attribute in S9 [?: whether ops
  want it sooner].
