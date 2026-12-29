## MODIFIED Requirements

### Requirement: A 2k8s-edge node runs the stock kubelet and containerd
An edge node SHALL run containerd, an unchanged upstream kubelet and `2k8s-kube-api`, each as a systemd
service. The kubelet SHALL use containerd through CRI and SHALL reach the API only at
`https://127.0.0.1:10550`.

#### Scenario: Fresh node
- **WHEN** `join.sh` runs on a host with containerd, for a cluster that has what `docs/requirements.md` asks for
- **THEN** `kubelet` and `2k8s-kube-api` are active, and the node is `Ready` within 5 minutes once it has a CNI config and, unless the hubs run with `--pod-cidrs=none`, a podCIDR
