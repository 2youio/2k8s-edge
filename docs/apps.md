# Apps on edge nodes

Other projects' apps and their own tests, with all pods on 2k8s-edge nodes: online, and through an outage in which containers,
services and hosts restart. More apps are to come.

| App | Version | Smoke | Outage | Suite | 2k8s-edge | Kubernetes |
|---|---|---|---|---|---|---|
| podinfo | 7.1.0 | passed | passed | passed, 3 tests | `main` | v1.37.0 |
| cert-manager | v1.22.0 | passed | passed | passed, 363 tests | `main` | v1.37.0 |

- **Smoke:** data is written, the app's pods restart, the data is read.
- **Outage:** the link to the core is cut. Then a container of each workload is killed, the kubelet and `2k8s-kube-api` restart, the pods of
  the network are killed, and the hosts restart, one after another and all at once. After each step the app must answer with its
  data within 5 minutes. When the link is back, no pod may have been replaced, and a change on the core must reach the app.
- **Suite:** the project's own tests, unchanged.

## What to know before an outage

**After a host has restarted offline, pods on other nodes do not find its pods through a Service until the link is back.** Restarted pods
get new addresses, and [other nodes learn them from the core only](../README.md#how-long-a-node-can-stay-disconnected). In every run here clients
on the other node had no answer from then on. Clients on the same node were served again after 20 to 30 seconds, most of which the host took to start.

So for an app that must answer through restarts of hosts:

- run a replica of it on each node that has clients;
- expect that members of a cluster on several nodes, such as a database with replicas, lose each other when a host restarts offline.

**Images must be on the node, and `imagePullPolicy` must not be `Always`,** or a pod does not start again offline.

## Each app

**podinfo** is the smallest app with data: one pod and a volume on its node.

**cert-manager** works without exceptions for what was run. A server with a certificate that cert-manager made keeps serving offline, as
the certificate is in a Secret the node has. Three tests of its suite passed only the second time. cert-manager itself renews nothing until the link is back.
Left out of its suite: ACME with its HTTP01 and DNS01 tests, Gateway and Ingress, Venafi, and the sample external issuer. They need an account, or servers
that the test cluster lacks.

## How they were run

- On 2027-01-01, with a build of `main`, on a test cluster in Docker made by kind: one control plane node and two edge nodes in one site.
- Volumes are directories of the nodes.

To run them again, start the workflow `apps`, or see [tests/apps](../tests/apps/README.md).
