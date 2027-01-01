# Design

Marks: [v] checked, with how; [i] inferred; [?] to check. Why there are suites, smoke tests, outages and layouts: [the app tests](../../reference/app-tests/README.md), T1 to T6.

## A1 — What the runner shares with the conformance runner

The choice of target nodes, the taint on all others, taking off `node-role.kubernetes.io/edge`, the record of where pods ran, the clean-up after a killed run, and exceptions are in
`tests/conformance` today [v: `place.go`, `undo.go`, `exceptions.go`]. They move to `tests/internal/target` and `tests/internal/exceptions`. The taint's key stays, so a clean-up knows runs of both.

One thing differs: an app leaves CRDs, webhooks and cluster roles, and a webhook without its pods blocks the whole cluster. So the runner notes all cluster-wide objects before the run, and at
the end deletes those that are new and were made by the install step or within the app's namespaces. It names the rest and leaves them, as the conformance runner does.

## A2 — The file of an app

```yaml
name: cert-manager
version: v1.22.0
source: {repo: cert-manager/cert-manager, commit: <sha>}
machine: ci                     # or big
needs: [volumes]                # what the cluster must have, else the app is skipped, with a word
install: {chart: …, digest: …, values: values.yaml}   # or manifests, or a script
ready: [deploy/cert-manager, deploy/cert-manager-webhook]
suite: {run: suite.sh, skip: […], report: junit.xml}  # the suite's results, as JUnit
smoke: smoke.sh                 # write | check
outage:
  serves: [deploy/podinfo]      # must be ready offline
  recovers: [deploy/cert-manager]
exceptions: […]
```

The scripts get a kubeconfig, the names of the target nodes and a directory for results. Whatever a script needs, such as Go or Java, is a container image named in the file, so that the host needs only Docker.
Rejected: our tests in Go, as one program. Most are ten lines of `kubectl` and a client of the app.

## A3 — The link and the hosts

Only the outage test needs more than the API. The runner calls a program given by `-link` with `cut`, `restore`, `restart-services <node>`, `restart-host <node>` or `kill-container <node> <pod> <container>`.
`tests/cluster/link.sh` is the one for `run.sh`'s clusters, by what `run.sh` does already: a paused proxy, and a restart of the container that is the host [v: `run.sh`]. Another cluster
brings its own. Without `-link` the outage test is not run, and the report says so.

Offline the runner cannot ask the core about the app. It asks the node: `crictl` for the containers, and a client pod in the site, started before the cut, for the app itself.

## A4 — What an outage test checks

- The client pod asks the app each second, from before the cut to after the reconnect. The report has the longest gap of each step.
- After each step everything in `serves` answers within 5 minutes, and `smoke.sh check` finds the data.
- After the reconnect, within 10 minutes: what is in `recovers` is ready; a change made on the core reaches the app; the pods have the same UIDs; an object deleted on the core during the outage is gone for a client on the edge.

The hosts restart one after the other: an app on two nodes may keep a quorum. Both at once is a second run, if the file asks for it.

## A5 — Images

An outage must not fail for want of an image. Before the cut the runner checks that no container of the app has `imagePullPolicy: Always` and that each image is on its node. If not, it stops with that reason rather than a
failed restart.

GitHub's runners share addresses, and registries limit pulls by address [i]. The workflow keeps the images of an app in its cache, by digest [?: size].

## A6 — A failure of the edge, or of the app

A suite that fails without an exception is run once more, only the failed tests. If they fail again, they run on core nodes of the same cluster, which `-target core` chooses. The report has one of: passed the second
time, fails on both, fails on the edge only. The last two fail the run, until there is an exception.
