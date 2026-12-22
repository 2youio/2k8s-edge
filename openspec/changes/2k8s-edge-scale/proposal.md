# Proposal

Stage S10 of `openspec/reference/2k8s-edge/README.md` (R10; decision D8). Needs S4; S6 and S7 for
the full load. Gates clusters beyond 1000 edge nodes, not the upgrade of today's clusters.

## Why

A cluster must hold 1000 edge nodes, possibly 10 000. Upstream Kubernetes tests up to 5000 nodes
[i], and we have not run k8s-dqlite or MicroK8s anywhere near that. D8 keeps per-edge costs small
by design, but the sum (200 000 watches, EndpointSlice fan-out, 333 lease writes/s at 10 000) has
to be measured before a customer cluster grows there.

## What Changes

- **Simulated edges.** A harness runs many edges as pods on load VMs. Each pod has a real
  `2k8s-kube-api` with its tunnel, cache and filters, plus a kwok-style fake kubelet that registers
  a Node, renews its Lease, reports pod status and watches as a kubelet does. A configurable set
  of fake DaemonSet clients (kube-proxy, coredns-edge, calico-node-edge, alloy-edge) do their real
  lists and watches. Each simulated edge has its own NAT'd connection to the NLB.
- **Steps: 1000, 3000, 5000, 10 000 edges.** At each step the harness measures:
  - apiserver latency (SLOs as upstream's: mutating p99 < 1 s, list p99 < 30 s);
  - k8s-dqlite CPU, memory and write latency;
  - hub memory and CPU;
  - watch count;
  - the EndpointSlice event rate per edge;
  - time to reconnect all edges after a hub restart and after a whole-core restart.
- **Scenarios:**
  - steady state;
  - a rolling 2k8s-hub upgrade;
  - one core node lost;
  - all edges of one site reconnecting;
  - a Deployment of 10 000 pods spread over sites;
  - a Service churning endpoints.
- **Outcome:** a capacity table in `openspec/reference/2k8s-edge/` and the supported edge count per
  core size. Where a step fails, the decision is one of:
  - watches shared by the clients of a node, for listed resources (`2k8s-kube-api-shared-watches`);
  - per-site EndpointSlice mirrors made on core;
  - etcd in place of k8s-dqlite;
  - a cap per cluster.

## Capabilities

### New Capabilities

- `2k8s-edge/capacity`: the edge counts a cluster supports and the SLOs it keeps at them.

### Modified Capabilities

None.

## Impact

- `tests/scale/` (harness, fake kubelet, fake clients), load VMs on os002 or EC2.
- Results in the reference directory; follow-up changes for any decision taken.
