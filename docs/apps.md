# Apps on edge nodes

Other projects' apps and their own tests, with all pods on 2k8s-edge nodes: online, and through an outage in which containers,
services and hosts restart. More apps are to come.

| App | Version | Smoke | Outage | Suite | 2k8s-edge | Kubernetes |
|---|---|---|---|---|---|---|
| podinfo | 7.1.0 | passed | passed | passed, 3 tests | `main` | v1.37.0 |
| cert-manager | v1.22.0 | passed | passed | passed, 363 tests | `main` | v1.37.0 |
| client-go | v0.37.4 | passed | passed | passed, 6 examples | `main` | v1.37.0 |
| Kubernetes' Java client | v28.0.0 | passed | passed | passed, 23 tests, 1 excepted | `main` | v1.37.0 |
| fabric8, a Java client | v8.0.0 | passed | passed | passed, 317 tests, 1 excepted | `main` | v1.37.0 |
| Kubernetes' Python client | v37.0.3 | passed | passed | passed, 51 tests | `main` | v1.37.0 |
| kube-rs, a Rust client | 5.3.0 | passed | passed | passed, 29 tests | `main` | v1.37.0 |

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

**A pod on an edge node logs in to the API with a token, not with a client certificate.** `kubernetes.default` leads to `2k8s-kube-api`, which
ends TLS and answers `401` to a certificate that is not the kubelet's. ServiceAccount tokens, which nearly all apps use, work.

**In a site, read EndpointSlices, not Endpoints.** In an Endpoints object a pod on an edge node
[sees only the pods on its own node](../README.md#sites-services-stay-local). A program that waits there for a pod of another node waits for ever.

**Images must be on the node, and `imagePullPolicy` must not be `Always`,** or a pod does not start again offline.

## Each app

**podinfo** is the smallest app with data: one pod and a volume on its node.

**cert-manager** works without exceptions for what was run. A server with a certificate that cert-manager made keeps serving offline, as
the certificate is in a Secret the node has. Three tests of its suite passed only the second time. cert-manager itself renews nothing until the link is back.
Left out of its suite: ACME with its HTTP01 and DNS01 tests, Gateway and Ingress, Venafi, and the sample external issuer. They need an account, or servers
that the test cluster lacks.

**The API clients** have their own tests run in a pod on an edge node, against the node's API. Besides, a program for each client keeps an informer of
ConfigMaps on each node, and takes part in a leader election. Its outage has a part of its own first, in which nothing restarts:

- While the link is cut, the informer keeps what it knew and nobody leads. An object is made and one deleted on the core.
- Within 2 minutes after the nodes are back, each informer has just what the core has, without a restart of the program, and one of them leads.
- After a restart of its container or its host, the link still cut, the informer is in sync with the objects of before.

What their tests found:

- Kubernetes' Java client has a test that logs in with a client certificate, which fails for the reason above. Two tests of kube-rs do so too, and are left out.
- Two tests of fabric8 want an Endpoints object with a pod on another node. One is an exception, as it fails
  unless both are on one node, and one, which would wait for ever, is left out.
- A test of Kubernetes' Python client lists, changes objects and then watches from that list. It missed events if the same list was read again
  meanwhile, and passed the second time: a fault of `2k8s-kube-api`, corrected since. Now it passes the first time, in each of three runs.
- A test of kube-rs asks the kubelet on `localhost`, which a pod cannot, and is left out.

## How they were run

- On 2027-01-01, with a build of `main`, on a test cluster in Docker made by kind: one control plane node and two edge nodes in one site.
- Volumes are directories of the nodes.

To run them again, start the workflow `apps`, or see [tests/apps](../tests/apps/README.md).
