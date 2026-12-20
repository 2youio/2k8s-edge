# Proposal

Stage S5 of `openspec/reference/2k8s-edge/README.md` (R5). Needs S4.

## Why

Clients that use client-go's discovery or a RESTMapper (controllers, `kubectl`, Helm, dynamic
clients) cannot start without `/api` and `/apis`. MetaServer on KubeEdge 1.22 passes only
`/version` and the health paths and answers `/apis` with "isn't supported"
(`ke/site-cluster/calico/README.md:1086-1118`); calico-node-edge needed per-ServiceAccount
copies of `system:discovery` to work around it.

## What Changes

- **Discovery passes through and is cached**: `/api`, `/apis`, `/api/v1`, `/apis/<group>/<version>`,
  aggregated discovery (`Accept: application/json;g=apidiscovery.k8s.io;v=v2;as=APIGroupDiscoveryList`
  and its protobuf form), `/version`, and `/openapi/v2` and `/openapi/v3` with its per-group
  paths. Cached per identity as any other answer, refreshed on reconnect and every 10 minutes
  while online.
- **Served offline** from the cache in the client's encoding, with the `ETag` the apiserver gave,
  so clients' disk caches stay valid.
- **Health paths** `/healthz`, `/livez`, `/readyz` answered by `2k8s-kube-api` itself: ready when
  its cache has loaded, whether or not the tunnel is up; `/readyz?verbose` names the tunnel's
  state as a non-failing check.
- The per-ServiceAccount `system:discovery` copies (`calico-edge-rbac.yaml:76-107`) are not needed
  for 2k8s-edge nodes; removed in S9 with KubeEdge.

## Capabilities

### New Capabilities

- `2k8s-edge/kube-api-discovery`: API discovery, OpenAPI and health on the edge.

### Modified Capabilities

None.

## Impact

- `ke/2k8s-edge/kube-api`: discovery paths, ETags, health.
- Live tests: `kubectl api-resources` and `kubectl explain` on the edge, online and offline.
