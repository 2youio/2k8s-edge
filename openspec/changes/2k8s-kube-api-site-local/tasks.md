# Tasks

## 1. Checks first

- [x] 1.1 The EndpointSlice controller copies a node's `topology.kubernetes.io/zone` into `zone` (from its source)

## 2. Labels

- [x] 2.1 How a node gets its site and its zone when it joins, and what a later change needs (`docs/install.md`)

## 3. Filter

- [x] 3.1 Filter EndpointSlices and Endpoints in get, list (each page) and watch, both encodings
- [x] 3.2 Own Node watch by name; re-send on site change
- [x] 3.3 Drop unchanged events; empty slices instead of deletes; the opt-out label
- [x] 3.4 On by default only for a node in a site; `edge.2you.io/site-local` and `Site.spec.siteLocal` say otherwise

## 4. Tests

- [x] 4.1 Unit tests for each scenario, both encodings
- [x] 4.2 On a cluster (kind 1.37): two nodes in two sites and one in none; ten requests to a Service stay in the site
- [x] 4.3 On a cluster: two nodes in one site see each other's endpoints. 4.2 has one node in each, which would see its own endpoints by the node's name too (CI, sites)
