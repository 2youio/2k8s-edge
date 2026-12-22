# Proposal

Stage S14 of `openspec/reference/2k8s-edge/README.md` (R14; decision D16). Needs S2 and S3.

## Why

2k8s-edge was designed around MicroK8s, the core of 2k8s clusters. Little of it needs that: most
parts use only the Kubernetes API. What does is a path under `/var/snap`, the address of the
apiserver, and the assumption that its flags can be set. Any conformant cluster should work, whoever
made it, and without 2k8s around it. It also gives the project what it lacks: a cluster that a test
can create and throw away.

## What Changes

- **Nothing of a distribution in the code.** Paths, ports, addresses and CA locations are flags or
  values of the manifests, with presets for kubeadm, k3s and MicroK8s.
- **Kubelet access without apiserver flags.** Where the egress selector (D4) cannot be configured but
  hubs run on the control plane's hosts, each edge node gets a virtual address that the apiserver dials
  and the host redirects to its own hub. The hub takes the connection into the node's tunnel as
  today. S11 later routes the same addresses through a provider's network.
- **A check at the start.** `2k8s-hub` finds out what the cluster has (kubelet client signer, bootstrap
  tokens, a working path to kubelets) and says what is missing, as conditions and events that kubectl
  shows, not only in its log.
- **Install without 2k8s.** One set of manifests per release, with the presets, and a page that joins a
  first edge node to an existing cluster.
- **Any CNI.** Calico stays optional. What an edge needs of a CNI is written down: pod addresses from
  `spec.podCIDR` without a call to the API, and a way between edges of a site.
- **Tests on real clusters in CI**, created for the run: kubeadm (kind) and k3s, with three
  Kubernetes versions (1.35 to 1.37), an edge node behind NAT in a container or VM, a join, exec, logs, a Service,
  and an outage.

## Capabilities

### New Capabilities

- `2k8s-edge/any-cluster`: what 2k8s-edge needs of a cluster, and how it behaves where something is
  missing.

### Modified Capabilities

None. `2k8s-edge/kubelet-access` (S3) keeps the egress selector as the preferred way.

## Impact

- `cmd/2k8s-hub`, `internal/hub`: the virtual addresses, the redirect on the host, the checks.
- `cmd/2k8s-kube-api`, `deploy/node`: the address on the edge's side.
- `deploy/`: presets, one install per release. `docs/`: install and requirements.
- `.github/workflows`: cluster tests, apart from the unit tests.
- Managed control planes stay S11.
