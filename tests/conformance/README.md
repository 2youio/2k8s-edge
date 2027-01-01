# Kubernetes conformance on edge nodes

Runs the upstream Kubernetes conformance tests, from the image
`registry.k8s.io/conformance` of the cluster's own version, with all pods of the
tests on the nodes you choose. Then puts the cluster back and reports.

**For test clusters only.** During a run, pods of the platform that restart may
wait or land on a node under test.

## Run

```sh
go run ./tests/conformance images -profile conformance   # what the nodes will pull
go run ./tests/conformance run -context test -confirm-test-cluster test \
    -target 2k8s-edge -profile quick -core-reaches-pods no
```

`run -h` lists all flags. Those that need thought:

- `-target` is `2k8s-edge`, `kubeedge` or `core`. `-nodes` and `-site` narrow it.
  The nodes must be in one site: the tests expect every pod to reach every other.
- `-core-reaches-pods` says whether core nodes can open connections to pod
  addresses on the nodes: `yes` with `--pod-ranges` of `2k8s-hub`, `no` without it for
  nodes behind NAT. Webhooks and the apiserver's proxy need it, and with `no` their tests may fail.
- `-pause namespace/name` scales a Deployment to zero for the run. Use it for a
  controller that puts the taint of edge nodes back; the run stops if one does.
- `-site-local on|off` switches site-local endpoints for the run, see below.

Do not run another Kubernetes e2e suite at the same time: the clean-up could not
tell its namespaces from the run's.

| Profile | Tests | Nodes, at least | At a time | Time limit |
|---|---|---|---|---|
| `quick` | 27, one or two for each thing an edge node does | 1 | 4 | 20 min |
| `conformance` | 395, all but serial | 2 | 8 | 3 h |
| `serial` | 29, evicts pods and fills nodes: needs `-allow-disruptive` | 2 | 1 | 3 h |

Kubernetes has many more e2e tests in the same image. These profiles run those of a SIG that are not conformance tests:

| Profile | Tests in 1.34 | in 1.37 | Time limit |
|---|---|---|---|
| `apps` | 59 | 61 | 1 h |
| `network` | 86 | 91 | 2 h |
| `node` | 178 | 356 | 2 h |
| `storage` | 1155 | 318 | 3 h |

They need two nodes and run eight tests at a time. Rules in [sigs.go](sigs.go) leave out what needs a cloud, ssh, a feature that is off by default, a driver, a program or a setting that
the cluster lacks, or an image that is no longer there, and what must run alone. The report has how many tests each rule left out, and the reasons of tests that left themselves out.

The workflow `conformance` runs `conformance` and `serial` on clusters of `tests/cluster/run.sh --keep --with conformance`; it is
started by hand before a release, and by the tag of a release, which then gets the results as a file. By hand it takes other profiles too.

On runners of GitHub Actions `conformance` and `serial` took 18 minutes each; `-limit` and `-procs` change the limits. Pulling the
images and the clean-up come on top.

Exit code: 0 good, 1 tests failed, 2 the runner failed.

## What it changes

- Makes the namespace `conformance-<run>` with the suite's pod, which runs on a
  core node, and binds its service account to `cluster-admin`.
- Puts the taint `conformance.2you.io/run=<run>:NoSchedule` on the nodes that are
  not under test. No pod is evicted.
- Scales the Deployments given with `-pause` to zero.
- Takes the taint `node-role.kubernetes.io/edge` off the nodes under test, and others
  only with `-lift-taint`: control-plane nodes stay out of a run on core nodes. What
  was there is kept in a node annotation.
- What the tests do: namespaces, CRDs, webhooks, priority classes, node labels.

At the end, after an error and after Ctrl-C it undoes this, and deletes platform
pods that had moved to a node under test and do not tolerate its taints. A second
Ctrl-C does not wait for the tests to stop, and loses their results. CRDs, priority
classes and nodes made during the run are named but left, as they may be yours.

If the runner was killed or lost the cluster:

```sh
go run ./tests/conformance clean-up -context test            # lists the runs
go run ./tests/conformance clean-up -context test -run <run>
```

## Read the report

Results are kept in `conformance-results/<run>/`: `report.md`, `junit_01.xml`,
`e2e.log` and `run.json`. They name your nodes: do not publish them unread.

- **Failures**: to be fixed. Any of them, or a test that did not run or is not in the suite, fails the run.
- **Failures that are excepted**: listed in [exceptions.yaml](exceptions.yaml) with
  a reason and a decision. These tests run all the same.
- **Exceptions no longer needed**: the test passed; remove the entry.
- **Tests that KubeEdge's own conformance run leaves out**: how they did here.

To tell a fault of the edge from one of the cluster, or KubeEdge from 2k8s-edge, run
the same profile on each and compare. `report` prints a report again.

```sh
go run ./tests/conformance compare conformance-results/<run> conformance-results/<run>
```

### Site-local endpoints

An edge node uses only the endpoints of its own site, and those that are on no node and in no zone, as some tests write
them. All nodes under test are in one site, so no test should notice; `-site-local off` turns the filter off on them, to
see whether a failure comes from it.

### How long pods stay on a lost node

By default pods stay on an edge node for as long as it is offline. For that the hub changes each pod once, and six conformance tests and some of the profile `node` find
its `generation` one too high: exceptions. With `edge.2you.io/autonomy-seconds=300` on the nodes, Kubernetes' own
limit, the hub changes nothing and these tests must pass. The workflow runs the profile `conformance` both ways.

### The published results

[docs/conformance.md](../../docs/conformance.md) has the results of the last full runs. Its second half, from "Results by
group" on, is the output of `go run ./tests/conformance table <run> <run>...`; the first half is written by hand.

## Another Kubernetes version

The suite always has the cluster's version. The profile `quick` and the exceptions name tests as
1.34 does; of their tags only the SIG counts, as the others change from version to version. A test
of `quick` that the suite does not have fails the run. The report names exceptions whose test is gone.

The unit tests look every name up in the lists of the versions that CI tests: `suite-v1.34.tsv`, also used for
KubeEdge's skips, and `testdata/suite-v*.txt`. For one more version make its list, and name it in `report_test.go`:

```sh
curl -fsSL https://raw.githubusercontent.com/kubernetes/kubernetes/v1.37.0/test/conformance/testdata/conformance.yaml |
    yq '.[].codename' | LC_ALL=C sort >tests/conformance/testdata/suite-v1.37.txt
```
