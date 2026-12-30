# Tasks

## 1. Before starting

- [ ] 1.1 envtest with the version in `go.mod`: a rule at the root of the CRD compares the new `spec` with the old `status`. If not, P3 needs an admission policy instead
- [ ] 1.2 kind, `--with calico-ipam`: calico-node starts on a node that no pool selects, and then the pool is made. Seen: the node gets its tunnel address, and a pod starts, without a restart of
  calico-node. If not, `docs/install.md` must say how the DaemonSet waits
- [ ] 1.3 The same cluster: an `IPPool` written through `crd.projectcalico.org/v1`, with the fields of P8 only, is used by calico-node and the CNI plugin

## 2. The CRD

- [ ] 2.1 `podCIDRMaskSize` in the spec; `podCIDR`, `nodeCIDRMaskSize` and `ipPool` in the status; the conditions `Ready` and `IPPoolReady` with their reasons; a column with the reason of
  `Ready`. The descriptions say what is used when. Check: `deploy/crds` is generated anew
- [ ] 2.2 The rules that a range and a block size in the status cannot be changed. Check: an envtest for each scenario of "The range and the block size stay"

## 3. The settings

- [ ] 3.1 Read and check `site-settings`, strictly, with the defaults. Check: unit tests with each field wrong, and without the ConfigMap
- [ ] 3.2 A change wakes all `Site`s; the right to read it, and the hub may not make it (`policy.yaml`). Check: `TestRBAC`, `policy_test.go`, and an envtest with a changed default

## 4. Site first

- [ ] 4.1 The hub makes no `Site`, and sets `Ready` and the finalizer. Check: unit tests for "Ready says that nodes can join" with pools, with podCIDRs and with neither
- [ ] 4.2 The allocator leaves the taint until the `Site` is `Ready`; the event `SiteNotReady`; a `Site` that becomes `Ready` wakes its nodes. Check: unit tests for "A new node waits for its Site"
- [ ] 4.3 The zone from the site, in the patch that takes off the taint, and on later changes; not while the controller of NodeGroups runs. Check: unit tests for each scenario
- [ ] 4.4 README "Sites", `docs/install.md` sections 3 and 4 and "Removal", `deploy/node/README.md`, `deploy/kubeedge/README.md`: make the `Site` first, one label, delete the `Site`s first
- [ ] 4.5 `tests/cluster/run.sh --sites`: `site-2` is made after its node, which waits until then and has the zone; the nodes join with the site label alone. `--with kubeedge`: the `Site` is made
  before the conversion

## 5. The pools

- [ ] 5.1 The search for a free range and the check of a given one. Check: unit tests for "A free range is chosen" and "A range overlaps nothing", and one with random ranges against a simple search
- [ ] 5.2 Make the pool, put it back, take one over. Check: envtests with Calico's CRD, a hub that ends after each write, and a status that was emptied
- [ ] 5.3 podCIDRs only from `--default-pod-cidr` while pools are made; the pool of a `Site` is no conflict for it. Check: unit tests
- [ ] 5.4 The deletion. Check: envtests for each scenario of "A Site goes after its nodes", with a clock of the test
- [ ] 5.5 `deploy/calico`: the rights and the admission policy, released as `2k8s-edge-calico.yaml`. Check: `TestRBAC`, a test of the policy, and the hub without the manifest
- [ ] 5.6 `openspec/reference/calico/README.md` and `docs/install.md`: the pools of sites are made by the hub, an example of `site-settings`, and the table of P2 with the choice between 25 and 26

## 6. The whole

- [ ] 6.1 `tests/cluster/run.sh --with calico-ipam` with `pools: calico`: a site with a chosen range and one that takes over a pool; the pods have addresses of their site's pool; a restart of a
  host offline; the deletion of a `Site` after its node
- [ ] 6.2 The plain test, `--sites`, `--with calico` and `--with kubeedge` pass
- [ ] 6.3 `openspec/reference/2k8s-edge/README.md`: D6 and D10 say who sets the zone, who makes a `Site`, and where the settings of all sites are; the state of S19
