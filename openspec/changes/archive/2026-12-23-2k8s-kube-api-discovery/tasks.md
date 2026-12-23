# Tasks

## 1. Discovery

- [x] 1.1 Pass through and cache `/version`, `/api`, `/apis`, group-version paths, aggregated discovery (JSON and protobuf), with ETags
- [x] 1.2 Refresh on reconnect and every 10 minutes
- [x] 1.3 `/openapi/v2`, `/openapi/v3` and group paths

## 2. Health

- [x] 2.1 `/healthz`, `/livez`, `/readyz` from local state; the tunnel and the certificates as non-failing verbose checks

## 3. Tests

- [x] 3.1 Unit tests for each scenario against the apiserver's own handlers, with client-go's discovery, a RESTMapper and kubectl's disk cache
- [x] 3.2 On CI's clusters: `kubectl get` in a pod on the edge, which needs discovery, online and offline, also in a container started offline
- [x] 3.3 On CI's clusters: `kubectl api-resources` and `kubectl explain`, online and offline (`discovers` in `tests/cluster/run.sh`, in every job of the workflow `cluster` that is not `--with` something)
