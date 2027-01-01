# Tasks

## 1. Machines

- [ ] 1.1 `run.sh --machines vm`: how the machines are made, with which image, and how long it takes. The plain test and the outage pass on them
- [ ] 1.2 `link.sh` for them: the restart of a host as a loss of power, not a shutdown

## 2. Network

- [ ] 2.1 NetworkPolicy with Calico: Kubernetes' own tests, network-policy-api, and cyclonus if it still works
- [ ] 2.2 Calico's own e2e
- [ ] 2.3 Gateway API conformance with Envoy Gateway
- [ ] 2.4 MetalLB, Multus
- [ ] 2.5 Linkerd, Istio: sidecars that start while offline need certificates from a control plane that may be on the edge or not

## 3. Storage and backup

- [ ] 3.1 NFS CSI driver, LVM LocalPV: also Kubernetes' own storage tests with each, by `-storage.testdriver`
- [ ] 3.2 Longhorn
- [ ] 3.3 Rook
- [ ] 3.4 Velero, with an S3 store in the cluster

## 4. Node agents and virtual machines

- [ ] 4.1 Kured, system-upgrade-controller
- [ ] 4.2 Akri
- [ ] 4.3 KubeVirt

## 5. Large apps

- [ ] 5.1 Strimzi, ClickHouse, Cassandra
- [ ] 5.2 Knative Serving, Dapr, KServe
- [ ] 5.3 GitLab

## 6. Load

- [ ] 6.1 kube-burner or ClusterLoader2 on two nodes with as many pods as a kubelet takes: memory of `2k8s-kube-api`, and the time to come back after an outage. Many nodes are S10
