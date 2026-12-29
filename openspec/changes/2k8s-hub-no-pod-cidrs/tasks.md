# Tasks

## 1. Before starting

- [ ] 1.1 kind, an edge node with `calico-ipam` and no podCIDR: kube-proxy with `InterfaceNamePrefix` and `cali`. A pod reaches a Service with a pod
  on its own node and `kubernetes.default`; the server sees the pod's own address

## 2. The hub

- [ ] 2.1 `--pod-cidrs=hub|none`: parse, refuse another value, and `none` with `--default-pod-cidr`
- [ ] 2.2 `podcidr.Allocator`: with `none` only the taint is removed, without reading Sites or pools
- [ ] 2.3 `podcidr.SiteStatus`: with `none` nothing about the range, and the old conditions removed
- [ ] 2.4 The description of `podCIDR` in the CRD `Site`: not used with `--pod-cidrs=none`

## 3. The node

- [ ] 3.1 `podaccess`: the facts of a node are complete once its Node was read, with or without a podCIDR

## 4. Tests

- [ ] 4.1 Unit tests for each scenario of the hub, and for 3.1
- [ ] 4.2 `tests/cluster/run.sh --with calico-ipam`: before `edge-2` joins again, kube-controller-manager gets `--allocate-node-cidrs=false` and the hubs `--pod-cidrs=none`.
  It joins without a podCIDR; pods, Services, `kubernetes.default` and a restart of its host offline work. `edge-1` keeps its podCIDR
- [ ] 4.3 The plain test and `--with calico` still pass

## 5. Docs

- [ ] 5.1 `docs/requirements.md` and `docs/install.md`: who gives podCIDRs, when none are needed, and which kube-proxy setting goes with that
- [ ] 5.2 `openspec/reference/calico/README.md`: `--pod-cidrs=none` and kube-proxy in the setup of `calico-ipam`
- [ ] 5.3 `deploy/node/README.md`: when the taint goes; `deploy/kubeedge/README.md`: `renew` is not needed with `none`
