## ADDED Requirements

### Requirement: Discovery online and offline
`2k8s-kube-api` SHALL serve `/version`, `/api`, `/apis`, `/api/v1` and `/apis/<group>/<version>`,
and aggregated discovery (`apidiscovery.k8s.io/v2`) in JSON and protobuf, with the content and
`ETag` of the apiserver's last answer to the same identity. While the tunnel is down it SHALL
serve them from the cache.

#### Scenario: api-resources offline
- **WHEN** `kubectl api-resources` runs on an edge node whose tunnel has been down for an hour
- **THEN** it lists the same resources as it did online, including custom resources

#### Scenario: Aggregated discovery in protobuf
- **WHEN** a client-go 1.30+ client asks for aggregated discovery with protobuf first
- **THEN** it gets an `APIGroupDiscoveryList` in protobuf

#### Scenario: Not modified
- **WHEN** a client sends `If-None-Match` with the cached `ETag`
- **THEN** it gets `304`, online or offline

### Requirement: Discovery follows the cluster
Cached discovery SHALL be refreshed on every reconnect and at least every 10 minutes while online.

#### Scenario: New CRD
- **WHEN** a CRD is installed while the tunnel is up
- **THEN** discovery on the edge lists it within 10 minutes

### Requirement: OpenAPI
`2k8s-kube-api` SHALL serve `/openapi/v2` and `/openapi/v3` with its group paths, passed through
online and from the cache offline.

#### Scenario: explain offline
- **WHEN** `kubectl explain pod.spec` runs on the edge while the tunnel is down, after it ran once online
- **THEN** it prints the field documentation

### Requirement: Health reflects the local cache, not the tunnel
`/healthz`, `/livez` and `/readyz` SHALL answer `200` once `2k8s-kube-api` has loaded its cache,
whether the tunnel is up or not. `/readyz?verbose` SHALL list the tunnel as a check that does not
fail the answer.

#### Scenario: Tunnel down
- **WHEN** the tunnel is down
- **THEN** `/readyz` answers `200` and `/readyz?verbose` shows the tunnel as down
