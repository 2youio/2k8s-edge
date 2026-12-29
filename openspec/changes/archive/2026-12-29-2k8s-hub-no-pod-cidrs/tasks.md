# Tasks

## 1. Before starting

- [x] 1.1 kind, an edge node with `calico-ipam` and no podCIDR: kube-proxy with `InterfaceNamePrefix` and `cali`. A pod reaches a Service with a pod
  on its own node and `kubernetes.default`; the server sees the pod's own address.
  Seen: with Kubernetes 1.37, also after a restart of the host offline (`tests/cluster/calico-ipam.sh`)

## 2. The hub

- [x] 2.1 `--pod-cidrs=hub|none`: parse, refuse another value, and `none` with `--default-pod-cidr`
- [x] 2.2 `podcidr.Allocator`: with `none` only the taint is removed, without reading Sites or pools
- [x] 2.3 `podcidr.SiteStatus`: with `none` nothing about the range, and the old conditions removed
- [x] 2.4 The description of `podCIDR` in the CRD `Site`: not used with `--pod-cidrs=none`

## 3. The node

- [x] 3.1 `podaccess`: the facts of a node are complete once its Node was read, with or without a podCIDR

## 4. Tests

- [x] 4.1 Unit tests for each scenario of the hub, and for 3.1
- [x] 4.2 `tests/cluster/run.sh --with calico-ipam`: before `edge-2` joins again, kube-controller-manager gets `--allocate-node-cidrs=false` and the hubs `--pod-cidrs=none`.
  It joins without a podCIDR; pods, Services, `kubernetes.default` and a restart of its host offline work. `edge-1` keeps its podCIDR
- [x] 4.3 The plain test and `--with calico` still pass. Seen: `--with calico`, `--with kubeedge` and, for the plain one, `--sites`, which has all its steps

## 5. Docs

- [x] 5.1 `docs/requirements.md` and `docs/install.md`: who gives podCIDRs, when none are needed, and which kube-proxy setting goes with that
- [x] 5.2 `openspec/reference/calico/README.md`: `--pod-cidrs=none` and kube-proxy in the setup of `calico-ipam`
- [x] 5.3 `deploy/node/README.md`: when the taint goes; `deploy/kubeedge/README.md`: `renew` is not needed with `none`
