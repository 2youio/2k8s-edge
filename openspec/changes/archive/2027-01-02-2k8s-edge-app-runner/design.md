# Design

Marks: [v] checked, with how; [i] inferred; [?] to check. Why there are suites, smoke tests, outages and layouts: [the app tests](../../../reference/app-tests/README.md), T1 to T6.

## A1 — What the runner shares with the conformance runner

The choice of target nodes, the taint on all others, taking off `node-role.kubernetes.io/edge`, the record of where pods ran, the clean-up after a killed run, and exceptions are in
`tests/conformance` today [v: `place.go`, `undo.go`, `exceptions.go`]. They move to `tests/internal/target`, and exceptions with the reading of JUnit files to `tests/internal/results`. The taint's key stays, so a clean-up knows runs of both.

One thing differs: an app leaves CRDs, webhooks and cluster roles, and a webhook without its pods blocks the whole cluster. So the runner notes all cluster-wide objects before the run, and at
the end deletes those that are new and were made by the install step or point into the app's namespaces. It names the rest and leaves them, as the conformance runner does.
The notes are in the run's namespace, for the clean-up of a killed run.

The order matters [v: unit tests, podinfo and cert-manager on a cluster]: custom resources go while their operator is there, for their finalizers; then the app is uninstalled; then what is left of
webhooks and APIServices, without which the deletion of namespaces hangs; then finalizers nobody will take off; then the namespaces and the rest.

## A2 — The file of an app

As [cert-manager's](../../../../tests/apps/corpus/cert-manager/app.yaml); all fields are in [app.go](../../../../tests/apps/app.go). What differs from the first draft, and why:

- `install` is a list of steps, each a chart, a manifest or a script: an app often needs a volume before, or a custom resource after. A chart is pinned by the SHA-256 of its archive, as
  repositories without OCI have no digest.
- `namespaces` has patterns of those that the app or its suite makes, so that the clean-up knows them, and `objects` those of cluster-wide objects: cert-manager's suite left about 100 [v].
- `client` is the image, if not one with curl, of the pods that use the app, one on each node, and the Secrets they need.
- `outage.change` is the script that changes something on the core after the reconnect.
- `suite.image` is a reference with a digest, or a directory of `tests/apps/images`.

The scripts get a kubeconfig, the names of the target nodes and a directory for results. Whatever a script needs, such as Go or Java, is a container image named in the file, so that the host needs only Docker.
Rejected: our tests in Go, as one program. Most are ten lines of `kubectl` and a client of the app.

## A3 — The link and the hosts

Only the outage test needs more than the API. The runner calls a program given by `-link` with `cut`, `restore`, `restart-services <node>`, `restart-host <node>` or `crictl <node> <argument>...`.
`tests/cluster/link.sh` is the one for `run.sh`'s clusters, by what `run.sh` does already: a paused proxy, and a restart of the container that is the host [v: `run.sh`, which calls it]. `link-ssh.sh` does the same
on hosts reached by ssh [v: on `run.sh`'s hosts, but for `restart-host`]. Another cluster brings its own. Without `-link` the outage test is not run, and the report says so.

Offline the runner cannot ask the core about the app. It asks the node: `crictl` for the containers, and a client pod in the site, started before the cut, for the app itself.

Of OpenYurt's autonomy tests [v: `test/e2e/autonomy/autonomy.go` of v1.7.0] one case was not in T3: the pods of the CNI, kube-proxy and DNS die during the outage. It is a step of its own now.

## A4 — What an outage test checks

- The client pod asks the app each second, from before the cut to after the reconnect. The report has the longest gap of each step.
- After each step everything in `serves` answers within 5 minutes, and `smoke.sh check` finds the data.
- After the reconnect, within 10 minutes: what is in `recovers` is ready; a change made on the core reaches the app; the pods have the same UIDs; an object deleted on the core during the outage is gone for a client on the edge.

**A client is asked only where the answer can be known.** Pods have new addresses after their host restarted offline, and other nodes learn them from the core only: that is the spec
("Another node of the site", in `disconnected-operation`), and podinfo showed it at once [v]. So after a host's restart a client must have an answer if a pod that serves is on its own node, or on a node that has not
restarted. The others are asked too, and the report names those without an answer.

The order of the ways is smoke, outage, suite: a suite may leave the app in any state.

The hosts restart one after the other: an app on two nodes may keep a quorum. Both at once is a second run, if the file asks for it.

## A5 — Images

An outage must not fail for want of an image. Before the cut the runner checks that no container of the app has `imagePullPolicy: Always` and that each image is on its node. If not, it stops with that reason rather than a
failed restart.

GitHub's runners share addresses, and registries limit pulls by address [i]. The first apps come from ghcr.io and quay.io, so the workflow keeps no images yet: when an app fails for that, it gets a cache, by digest [?: size].

## A6 — A failure of the edge, or of the app

A suite that fails without an exception is run once more, only the failed tests, unless they are more than 20. If they fail again, they run once on core nodes of the same cluster, which `-target core` chooses. The report has one of: passed the second
time, fails on both, fails on the edge only. The last two fail the run, until there is an exception.
