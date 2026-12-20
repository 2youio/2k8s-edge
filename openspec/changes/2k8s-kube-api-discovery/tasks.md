# Tasks

## 1. Discovery

- [ ] 1.1 Pass through and cache `/version`, `/api`, `/apis`, group-version paths, aggregated discovery (JSON and protobuf), with ETags
- [ ] 1.2 Refresh on reconnect and every 10 minutes
- [ ] 1.3 `/openapi/v2`, `/openapi/v3` and group paths

## 2. Health

- [ ] 2.1 `/healthz`, `/livez`, `/readyz` from local state; tunnel as a non-failing verbose check

## 3. Tests

- [ ] 3.1 Unit tests for each scenario against envtest
- [ ] 3.2 Live: `kubectl api-resources` and `kubectl explain` on a 2k8s-edge node, online and with the tunnel cut
