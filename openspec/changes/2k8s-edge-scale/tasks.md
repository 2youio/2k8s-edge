# Tasks

## 1. Harness

- [ ] 1.1 Simulated edge pod: real `2k8s-kube-api`, fake kubelet (Node, Lease, pod status, watches), fake DaemonSet clients
- [ ] 1.2 Load VMs, NAT per simulated edge, a run script with the steps and scenarios
- [ ] 1.3 Dashboards: apiserver SLOs, k8s-dqlite, hubs, watches, events per edge

## 2. Runs

- [ ] 2.1 1000 edges, all scenarios
- [ ] 2.2 The hub's write to its own Node before a new kubelet connection (D4), with 1000 edges scraped by metrics-server and by
  Prometheus, through the shared port and through `--kubelet-proxy-listen`: writes/s per hub (at most 10), what they cost the
  apiserver, k8s-dqlite and all who watch Nodes, the added time per connection, and connections refused after 5 s
- [ ] 2.3 3000, 5000, 10 000, until a step fails

## 3. Outcome

- [ ] 3.1 Capacity table in `openspec/reference/2k8s-edge/`; decision and follow-up change for any bottleneck
