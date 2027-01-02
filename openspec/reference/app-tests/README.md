# Apps and test suites for 2k8s-edge — reference

What to run on edge nodes beside Kubernetes' conformance tests: the test suites of other projects, and popular apps with short tests of our own.
This is the whole corpus, the decisions on how to run it, and the order of work. Each stage is a change in `openspec/changes/`.
What an app has shown goes to `docs/apps.md`, not here.

Marks: **[v]** checked, with how; **[i]** inferred; **[?]** to check. Looked up on 2027-01-01. Nothing of this has been run on 2k8s-edge yet.

## Why

- Conformance tests say that an edge node behaves as Kubernetes does, while it is connected. They say nothing of operators, charts and client libraries.
- **No upstream suite tests an outage** as 2k8s-edge means it: the core gone for hours, and containers, services and hosts that restart meanwhile. Apps differ most there:
  what they ask for when they start, and what they do when they cannot renew a lease.

## Decisions

### T1 — An app is tested three ways

| Way | What | Who wrote it |
|---|---|---|
| **suite** | the project's own e2e tests, unchanged, on a cluster that is there already | the project |
| **smoke** | install, write data, restart the pod, read the data | we, for apps without a suite that fits |
| **outage** | T3 | we, for every app that has a part to run on the edge |

A suite that only makes its own cluster is not used: that cluster has no edge nodes. Then the app gets a smoke test.

### T2 — Two layouts

- **`edge`:** all pods of the app and of its tests are on the edge nodes of one site, whose pods reach each other. This is the layout of the conformance runs. The
  suite must pass but for listed exceptions.
- **`split`:** operators on the core, what they manage on the edge. Likely the more common use, and not the same: **ordinary pods of the core do not reach pods on edge nodes** (D17). An operator
  that only uses the API works; one that calls its pods does not, without a CNI that joins both. The result is a table of what works, not pass or fail.

### T3 — The outage test

1. Install while connected, wait until the app is ready, write data.
2. Cut the link. The app must go on serving clients in its site.
3. Kill a container. Restart `2k8s-kube-api` and the kubelet. Restart the host.
4. After each: the app serves again, and the data is there.
5. Restore the link. Within 10 minutes the operator is ready and reconciles a change; no pod was replaced, and nothing that was deleted comes back.

**What must work is serving, not controlling.** Writes are refused offline (D7), so an operator that holds a lease loses it, and most then exit and restart until the link is back [i]. That is
expected: each app names the parts that must serve offline. An operator need only recover.

Known before the first run:

| App | What it does without the apiserver | So |
|---|---|---|
| CloudNativePG | the primary stops PostgreSQL if it cannot renew its lease **and** either cannot reach one of the other instances or hears from one that another is to be primary. On by default, and never with a single instance [v: `docs/src/instance_manager.md`, "Primary Isolation"] | an outage alone should be harmless with all instances in one site [i]; the restart of one of two hosts is not. To try, also with `isolationCheck` off, which risks two primaries if instances are in more than one place |
| Zalando's operator (Patroni) | the primary is demoted when the leader lock cannot be updated, unless `failsafe_mode` is on; it is off by default [v: docs of both] | test with it on, and say so in `docs/apps.md` |
| anything with `imagePullPolicy: Always` | does not restart offline (D7, Q8) | the entry sets `IfNotPresent`; where a chart cannot, it is an exception |

### T4 — One file per app

`tests/apps/corpus/<app>/app.yaml` has: the project's version, pinned, and where it comes from, by commit or digest; the way to install it; the images; which ways of T1 and layouts of T2 it has;
what it needs (volumes, a CNI that enforces NetworkPolicy, a device, a big machine); the command of the suite, with what is left out; what must serve offline, and how to ask it; exceptions.

An **exception** has the test's full name, a reason and the decision behind it, as in `tests/conformance/exceptions.yaml`. A failure without one fails the run. One that passes is reported.
What fails on core nodes of the same cluster too is not the edge's problem, and the report says so.

### T5 — Where and when

- **Not on each push.** Weekly, and before a release, started by hand. A weekly failure does not block a release by itself: someone looks at it.
- **Two classes of machines.** `ci`: GitHub's runners, kind with two edge nodes in Docker. `big`: a Linux machine with virtual machines as edge nodes, for what needs block devices, nested
  virtualisation or much memory. It is started by hand; CI never depends on it.
- **Versions** are raised on purpose, one commit per app, never `latest`.

### T6 — Other people's code

The suites and charts run with full rights on the test cluster, and some on the host that starts them. So: test clusters only, as for the conformance runner; in CI without secrets and with a
read-only token; no suite that needs an account in a cloud. Suites are fetched, not copied here. Where a test is ported, its licence is kept.

## The corpus

**How sure:** *docs* — the project's docs or its Makefile tell how to run the suite against a cluster that is there [v]; *dir* — there is a directory with e2e tests, but how to run it on such a
cluster is to be found out [?]. Stage numbers are below.

### Kubernetes' own

| Suite | Tests on the edge | How sure | Stage |
|---|---|---|---|
| `e2e.test` beyond conformance, from the image we use already | apps, network, node, storage | [v] the image; [?] what fits | S19 |
| the same with `-storage.testdriver` | a CSI driver that is installed already | docs | S24 |
| kubernetes-sigs/network-policy-api | NetworkPolicy and its successors | dir | S24 |
| mattfenwick/cyclonus | many combinations of NetworkPolicy; last change 2024 | [?] | S24 |
| kubernetes/perf-tests (ClusterLoader2), kube-burner | many pods, Services and watches on **two** nodes. Many nodes are S10 | dir | S24 |

### API clients

They test the cache most directly: other encodings, watches, informers and their restarts, and leader election.

| Client | How sure | Stage |
|---|---|---|
| kubernetes-client/python, `kubernetes/e2e_test` | dir | S21 |
| kubernetes-client/java, `e2e` | dir | S21 |
| fabric8io/kubernetes-client, `kubernetes-itests` | dir | S21 |
| kube-rs/kube, `e2e` and `examples` | dir | S21 |
| kubernetes/client-go, `examples` (in-cluster, leader election, workqueue) | dir | S21 |

### Certificates, secrets, policy

| App | Ways | How sure | Stage |
|---|---|---|---|
| cert-manager | suite, outage | dir; `make/e2e.sh` takes focus and skip | S20 |
| Vault (`vault-helm`) | suite, outage | docs | S23 |
| External Secrets | suite | dir | S23 |
| Secrets Store CSI driver | suite, outage | dir (bats) | S23 |
| Kyverno | suite | dir (chainsaw) | S23 |
| Gatekeeper | suite | dir (bats) | S23 |
| Reloader | suite | dir | S23 |
| Trivy operator | suite | dir | S23 |

### Delivery and workflows

| App | Ways | How sure | Stage |
|---|---|---|---|
| Argo CD | suite, outage | docs | S22 |
| Argo Rollouts, Argo Workflows | suite | dir | S23 |
| Flux | smoke, outage | its repository's `tests` are partly for clouds [i] | S23 |
| Tekton Pipelines | suite | docs | S23 |
| GitHub's runner controller | suite | dir; needs an account [i], else smoke | S23 |
| Crossplane | suite | dir | S23 |
| Jenkins, Harbor | the charts' tests, smoke | dir | S23 |
| GitLab | smoke | [?] | S24 |

### Monitoring

| App | Ways | How sure | Stage |
|---|---|---|---|
| Prometheus Operator | suite, outage | docs | S22 |
| Grafana with Loki | smoke, outage | charts in grafana-community/helm-charts [v] | S22 |
| kube-prometheus, metrics-server | suite | dir | S23 |
| OpenTelemetry operator | suite | dir | S23 |
| VictoriaMetrics operator | suite | dir | S23 |
| Fluent Bit, Vector | smoke, outage: logs of the outage arrive later | no suite for a cluster [i] | S23 |

### Databases and messaging

| App | Ways | How sure | Stage |
|---|---|---|---|
| CloudNativePG | suite, outage | docs: `make e2e-test-existing-cluster` | S22 |
| Valkey (`valkey-helm`) | smoke, outage | chart [v] | S22 |
| RabbitMQ cluster operator | suite, outage | dir | S22 |
| Zalando's PostgreSQL operator | suite, outage | dir | S23 |
| Percona's operators for MySQL, PostgreSQL, MongoDB | suite, outage | dir | S23 |
| Redis operator (OT-CONTAINER-KIT) | suite, outage | dir (chainsaw) | S23 |
| MariaDB operator, MySQL operator, MongoDB operator | smoke, outage | [?] | S23 |
| NATS, with NACK | smoke, outage | chart [v]; NACK: dir | S23 |
| Strimzi (Kafka) | suite, outage | docs: uses the kubeconfig's context | S24 |
| ClickHouse operator | suite, outage | dir | S24 |
| Cassandra (`cass-operator`) | suite, outage | docs | S24 |

### Scaling, batch, serverless

| App | Ways | How sure | Stage |
|---|---|---|---|
| KEDA | suite: the scalers that need no cloud | dir, with a script for smoke tests | S23 |
| Kueue, JobSet, Volcano | suite | dir | S23 |
| Spark operator | suite | dir | S23 |
| OpenKruise, Descheduler | suite | dir | S23 |
| Knative Serving | suite | docs | S24 |
| Dapr | suite | dir | S24 |
| KServe | suite | dir | S24 |

### Devices and node agents

| App | Ways | How sure | Stage |
|---|---|---|---|
| Node Feature Discovery | suite | docs: `KUBECONFIG` in its Makefile | S23 |
| DRA example driver | suite, outage | dir | S23 |
| node-problem-detector | suite | dir | S23 |
| Kured, system-upgrade-controller | smoke: one node after the other restarts and comes back | dir | S24 |
| Akri | suite | dir | S24 |
| KubeVirt | suite | docs | S24 |
| NVIDIA's device plugin and GPU operator | suite | dir; needs a GPU | not planned |

### Network

| App | Ways | How sure | Stage |
|---|---|---|---|
| Traefik | smoke, outage | its suite runs Traefik outside a cluster [i] | S23 |
| Gateway API conformance, with Envoy Gateway | suite | dir | S24 |
| Calico's own e2e | suite | docs | S24 |
| MetalLB, Multus | suite | dir | S24 |
| Istio, Linkerd | suite | dir | S24 |

### Storage and backup

| App | Ways | How sure | Stage |
|---|---|---|---|
| local-path-provisioner | suite, outage | dir | S23 |
| NFS CSI driver | suite | dir | S24 |
| LVM LocalPV | suite, outage | dir; needs a block device | S24 |
| Longhorn | suite, outage | docs | S24 |
| Rook (Ceph) | suite | dir; needs block devices | S24 |
| Velero | suite | docs; needs an S3 store, one in the cluster | S24 |

### Popular apps, and apps of the edge

Smoke and outage, all in S23 but for those of S22. Where the chart or manifest comes from is to be settled for each [?], but for those with a mark.

| Kind | Apps |
|---|---|
| Web | podinfo (S20; the chart has tests [v]), Online Boutique (manifests [v]), WordPress, Nextcloud (chart [v]) |
| Edge and IoT | Mosquitto (S22), EMQX, Node-RED, Home Assistant, InfluxDB, Frigate with a recorded video |
| Data and AI | MySQL, an S3 store such as SeaweedFS, Ollama with a small model |

### Other edge projects

The autonomy tests of OpenYurt (`test/e2e/autonomy`) [v: the directory]. They go by its own components, so they cannot run here unchanged [i]. S20 has read them for cases that T3 lacked.

### Left out

| What | Why |
|---|---|
| Kubernetes' `e2e_node`, `critest`, `csi-sanity` | they test the kubelet, containerd and a CSI driver directly, without 2k8s-edge [i] |
| ingress-nginx, MinIO | archived [v] |
| Cilium's connectivity test | Cilium in place of kube-proxy is not tried with 2k8s-edge. A question for a stage of its own |
| Chaos Mesh, Litmus, Krkn | T3 breaks what matters here with less: the link, containers, services and the host |
| Sonobuoy | `tests/conformance` runs the same image, and places the pods |
| external-dns, cloud providers' drivers | need accounts |

## Stages

They continue the stages of [2k8s-edge](../2k8s-edge/README.md#stages-in-order-of-work).

| # | Stage | Needs | Change |
|---|---|---|---|
| S19 | More of Kubernetes' own tests, as profiles of the runner we have | S13 | [`2k8s-edge-kubernetes-e2e`](../../changes/archive/2027-01-02-2k8s-edge-kubernetes-e2e/) |
| S20 | The runner for apps, with the outage test; podinfo and cert-manager | S7, S13 | [`2k8s-edge-app-runner`](../../changes/archive/2027-01-02-2k8s-edge-app-runner/) |
| S21 | API clients | S20 | [`2k8s-edge-client-tests`](../../changes/archive/2027-01-02-2k8s-edge-client-tests/) |
| S22 | The first apps: Argo CD, Prometheus Operator, CloudNativePG, Valkey, RabbitMQ, Mosquitto, Grafana with Loki | S20 | [`2k8s-edge-first-apps`](../../changes/2k8s-edge-first-apps/) |
| S23 | The rest that fits GitHub's runners | S22 | [`2k8s-edge-more-apps`](../../changes/2k8s-edge-more-apps/) |
| S24 | What needs a big machine, or a CNI of its own | S22 | [`2k8s-edge-heavy-apps`](../../changes/2k8s-edge-heavy-apps/) |
| S25 | Operators on the core, apps on the edge | S22 | [`2k8s-edge-split-apps`](../../changes/2k8s-edge-split-apps/) |

S19 and S20 can go at the same time; so can S21 and S22, and after them S23, S24 and S25.
