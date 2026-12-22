# Proposal

**Not scheduled, nothing of it is built.** Optional stage S12 of `openspec/reference/2k8s-edge/README.md` (R10; decisions D5
and D8). Written ahead so that S10 has a worked-out answer if the number of watches is a problem.
Needs S4. Start it only when S10, or a cluster in use, shows that need.

## Why

`2k8s-kube-api` opens one upstream watch per identity and selection (D5). Several clients on a node
read the same objects: kube-proxy, CoreDNS and a CNI's agent all watch Services and
EndpointSlices, each as its own ServiceAccount and with its own selector. So the node holds several
watches of the same data, receives each change several times over the tunnel, and stores it several
times. At 10 000 edges D8 estimates some 200 000 watches.

Sharing data between identities weakens the simplest guarantee of the cache: that a client is
answered only with what the apiserver gave that client. So it is off by default, and is turned on
resource by resource.

## What Changes

- **An opt-in list of shared resources**, built-in ones and custom resources alike, each named by
  group, version and resource. It is empty by default, and an empty list leaves the cache exactly as
  S4 built it. It lives in a ConfigMap (D12):

  ```yaml
  apiVersion: v1
  kind: ConfigMap
  metadata:
    name: kube-api-config
    namespace: 2k8s-edge
  data:
    config.yaml: |
      sharedResources:
      - {group: "", version: v1, resource: services}
      - {group: discovery.k8s.io, version: v1, resource: endpointslices}
      - {group: crd.projectcalico.org, version: v1, resource: ippools}
  ```

- **One upstream watch per listed resource on a node**, of the whole resource. It feeds every
  identity that the apiserver allows to read it, whatever their namespaces and selectors.
- **Every client is still authorized by the apiserver, with its own credentials.** Before a client
  is served from the shared set, and every 5 minutes after, `2k8s-kube-api` asks a
  `SelfSubjectAccessReview` as that client. A refusal ends its watches.
- **No new rights.** The shared watch uses the credentials of one of the clients that may read the
  whole resource. `2k8s-kube-api` gets no read rights of its own.
- **Secrets are never shared**, listed or not.
- **Reads that ask for the newest state still go to the apiserver** as their client. Only watches,
  and reads that accept a cached answer, are deduplicated.

The deduplication is within one node. Sharing between nodes would have to happen in `2k8s-hub`,
which would then read API traffic and hold read rights (against D2). See design.md.

## Capabilities

### New Capabilities

- `2k8s-edge/shared-watches`: which resources a node's clients may share a watch of, how each client
  is authorized, and what is never shared.

### Modified Capabilities

- `2k8s-edge/kube-api-cache` (S4), once it is in `openspec/specs/`: "Answers are cached per identity"
  and "Every request is authorized by the apiserver as its client" get an exception for listed
  resources. The delta is written when this change starts (task 1.3).

## Impact

- `2k8s-edge` repository: `internal/kubeapi/cache` (a shared selection beside the per-identity ones,
  the access reviews, the store's layout) and `cmd/2k8s-kube-api` (reading the ConfigMap).
- RBAC: the Role that lets nodes read `kubelet-config` (S8) also names `kube-api-config`.
- Audit log: the shared watch appears under the client whose credentials it uses. The other clients
  appear only through their access reviews.
- Nothing changes on clusters that list no resource.
