# Proposal

Stage S14 of `openspec/reference/2k8s-edge/README.md` (R14; decision D16). Needs S2 and S3.

## Why

Most parts of 2k8s-edge use only the Kubernetes API. What could tie it to one distribution is a path, the address of
the apiserver, and flags of the control plane. Any conformant cluster should work, whoever made it. It also gives the
project a cluster that a test can create and throw away.

## What Changes

- **Nothing of a distribution in the code, and one manifest for all.** The hub finds the apiservers in the
  EndpointSlice `default/kubernetes`, and runs where either label of control plane nodes is.
- **Kubelet access without apiserver flags** (D4): one port for all edge kubelets, which the control plane's hosts
  redirect to their hubs.
- **A check at the start.** `2k8s-hub` finds out what the cluster has (a working redirect to
  the hub, signers of kubelet client certificates and of those for `kubernetes.default`, authorization) and says what is missing, as conditions and events that kubectl
  shows, not only in its log.
- **Install with kubectl alone.** One set of manifests per release, and a page that joins a
  first edge node to an existing cluster.
- **Any CNI.** Calico stays optional. What an edge needs of a CNI is written down: pod addresses from
  `spec.podCIDR` without a call to the API, and a way between edges of a site.
- **Tests on real clusters in CI**, created for the run: kubeadm (kind) and k3s with Kubernetes 1.34 to
  1.37, MicroK8s with 1.34, an edge node that the core cannot dial, a join, exec, logs, a Service,
  and an outage.

## Capabilities

### New Capabilities

- `2k8s-edge/any-cluster`: what 2k8s-edge needs of a cluster, and how it behaves where something is
  missing.

### Modified Capabilities

None. `2k8s-edge/kubelet-access` is S3's.

## Impact

- `cmd/2k8s-hub`, `internal/hub`: the redirect on the host, the lookup by address, the checks.
- `cmd/2k8s-kube-api`, `deploy/node`: the kubelet's port.
- `deploy/`: one install per release. `docs/`: install and requirements.
- `.github/workflows`: cluster tests, apart from the unit tests.
- Managed control planes stay S11.
