# Proposal

Stage S5 of `openspec/reference/2k8s-edge/README.md` (R5). Needs S4.

## Why

Clients that use client-go's discovery or a RESTMapper (controllers, `kubectl`, Helm, dynamic
clients) cannot start without `/api` and `/apis`.

## What Changes

- **Discovery passes through and is cached**: `/api`, `/apis`, `/api/v1`, `/apis/<group>/<version>`,
  aggregated discovery (`Accept: application/json;g=apidiscovery.k8s.io;v=v2;as=APIGroupDiscoveryList`
  and its protobuf form), `/version`, and `/openapi/v2` and `/openapi/v3` with its per-group
  paths. Cached per identity as any other answer. Online each request is checked with the apiserver;
  what is stored is refreshed after a reconnect and every 10 minutes.
- **Served offline** from the cache in the client's encoding, with the `ETag` the apiserver gave,
  so clients' disk caches stay valid. `/version` and unaggregated discovery have none.
- **Health paths** `/healthz`, `/livez`, `/readyz` answered by `2k8s-kube-api` itself: ready when
  its cache has loaded, whether or not the tunnel is up; `/readyz?verbose` names the state of the tunnel and of the
  node's certificates as non-failing checks.

## Capabilities

### New Capabilities

- `2k8s-edge/kube-api-discovery`: API discovery, OpenAPI and health on the edge.

### Modified Capabilities

None.

## Impact

- `internal/kubeapi/discovery`; `cmd/2k8s-kube-api`: health.
