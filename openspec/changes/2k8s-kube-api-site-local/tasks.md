# Tasks

## 1. Checks first

- [ ] 1.1 On dev: every endpoint of an edge Service carries its node's `topology.kubernetes.io/zone` in `zone`; record which edge nodes today have a site but no zone, or the reverse
- [ ] 1.2 List the Services that must reach any site today (candidates for the opt-out)

## 2. Labels

- [ ] 2.1 `edge-zone.sh` and the node installer: zone from `topology.2you.io/site`, none without a site

## 3. Filter

- [ ] 3.1 Filter EndpointSlices and Endpoints in get, list (each page) and watch, both encodings
- [ ] 3.2 Own Node watch by name; re-send on site change
- [ ] 3.3 Drop unchanged events; empty slices instead of deletes; the opt-out label

## 4. Tests

- [ ] 4.1 Unit tests for each scenario, both encodings
- [ ] 4.2 Live: the endpoint-filtering checks on 2k8s-edge nodes in two sites and one in none
