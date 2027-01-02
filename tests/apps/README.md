# Other projects' apps on edge nodes

Installs an app on the edge nodes of a test cluster, runs the project's own tests, uses the app through an outage in which its hosts restart,
then puts the cluster back and reports. The apps are in `corpus`, their results in [docs/apps.md](../../docs/apps.md).

**For test clusters only.** The apps and their tests are other people's code, with full rights on the cluster. The scripts run in
containers on your host, with a kubeconfig of the cluster.

## Run

It needs Docker and Go, and here [kind](https://kind.sigs.k8s.io) and `kubectl` too:

```sh
tests/cluster/run.sh --keep --with conformance kind 1.37
go run ./tests/apps run -kubeconfig dist/kubeconfig -context kind-2k8s-edge-test \
    -confirm-test-cluster kind-2k8s-edge-test -link tests/cluster/link.sh podinfo
```

Without a name all apps run, one after another. `run -h` lists all flags; those for choosing nodes are
[the conformance runner's](../conformance/README.md). Others that need thought:

- `-link` is a program that cuts the link and restarts hosts, see below. Without it no outage is tested, and the report says so.
- `-has` says what the runner cannot see: that the cluster enforces NetworkPolicy, or has a device. An app that needs more than there is, is skipped.
- `-ways` leaves out some of `smoke`, `outage` and `suite`.

Exit code: 0 good or skipped, 1 an app failed, 2 the runner failed. Each run has a directory with `report.md`, `report.xml` (JUnit),
`run.json`, the log of the scripts and the results of the suite. After a failure `state-*.log` has the app's pods, events and logs. `report DIR` makes the report again, `table DIR...` the table of docs/apps.md.

## What it tests

| Way | |
|---|---|
| `smoke` | writes data, restarts the app's pods, reads the data, from a client pod on each node |
| `outage` | see below; after `smoke` |
| `suite` | the project's tests. Those that fail run once more, if they are not more than 20, and if they fail again, on core nodes: what fails there too is not the edge's problem. All but those that pass the second time fail the run, unless there is an exception |

The outage, in steps. After each, all that must work offline runs, answers the clients, and has the data, within 5 minutes:

1. The link breaks. Something is deleted on the core.
2. A container of each workload is killed.
3. The kubelet and `2k8s-kube-api` restart, host by host.
4. The pods of `kube-system` on a host are killed: DNS, kube-proxy and the CNI.
5. Each host restarts, one after another, then, if the app's file says so, all at once.
6. The link is back. Within 10 minutes the nodes are Ready, and all workloads; no pod was replaced, what was deleted is gone for clients on the edge, and
   a change on the core reaches the app.

Pods have new addresses after their host has restarted, and [other nodes learn them from the core only](../../README.md#how-long-a-node-can-stay-disconnected).
So a client on a node must have an answer only if a pod that serves is on its node, or on one that has not restarted. The report names the others that had none.

Before the link breaks, the runner fails an app that could not start offline anyway: one with `imagePullPolicy: Always`, or without an image on its node.

## What it changes

As [the conformance runner](../conformance/README.md#what-it-changes): taints, for the run. And what the app installs. The runner notes all cluster-wide
objects before, in the namespace `app-<run>`, and at the end, after an error and after Ctrl-C deletes those that are new: first custom resources, while
their operator is there, then the app, webhooks and aggregated APIs, the namespaces and the rest. What was made after the installation and does not
point into the app's namespaces may be someone else's: it is left, and named, unless its name matches `objects` in the app's file.
Images stay on the nodes until the kubelet collects them, also those that the runner loaded.

After a killed run:

```sh
go run ./tests/apps clean-up -context test -link tests/cluster/link.sh          # lists the runs it finds
go run ./tests/apps clean-up -context test -link tests/cluster/link.sh -run all
```

## Add an app

Make `corpus/<name>/app.yaml`; [podinfo](corpus/podinfo/app.yaml) is a small one, [app.go](app.go) has all fields. Versions are pinned: a
commit, charts and manifests by SHA-256, images by digest. The unit tests check all files.

| Script | Runs | Does |
|---|---|---|
| `install`: `script` | on your host, in an image with `kubectl`, `helm`, `curl` and `jq` | is called with `install` or `uninstall`; a chart or a manifest needs none |
| `smoke` | in the client pod, with `sh` and the image of `client`, which has `curl` if not set | `ping`: the app answers. `write VALUE`, and `check VALUE`, which fails if it is not there |
| `outage`: `change` | as `install` | changes something on the core after the outage, and waits until the app has it |
| `outage`: `brief` | | `true` adds a short cut without restarts before the long one. `change` is then called with `meanwhile` too, while the link is cut: it changes something on the core, and with `after`, when the link is back: it waits until the app has it. The smoke script then has `offline`, which fails until the app has lost the core |
| `suite`: `run` | as `install`, in an image of its own: a reference, or the name of a directory in `images` | leaves JUnit files in `$RESULTS`, and may fail. If set, `$SKIP` names those to leave out, patterns as the script takes them with `\|` between them, and `$ONLY` a file with the names of the tests to run again |

With `pod: true` the suite runs in a pod on an edge node, as a ServiceAccount with all rights. `/app` and `/common` are there as files without directories, and there is no `/cache`.

`images` names directories of [`images`](images) that are built for the app's commit and loaded onto the nodes, as that of a suite in a pod always is. A script
whose name starts with `common/` is in [`common`](common), for several apps: the API clients run the same program, a DaemonSet with an informer, a leader election and a write.

They have `NS`, the app's namespace, and on your host also `KUBECONFIG`, `VERSION`, `REPO`, `COMMIT`, `NODES`, `IMAGES`, the references of the images on the nodes, the app's directory in `/app`, and `/cache`, which is kept.

`testdata/broken` has two apps that must fail, to see that the outage test finds it: `run -corpus tests/apps/testdata/broken`.

An exception has the full name of a test or a step, a reason, and the decision behind it. One that is not needed any more is reported.

## Another cluster

`-link` is a program that takes:

| | |
|---|---|
| `cut`, `restore` | breaks the way between the core and the edge, for packets both ways; restores it. `cut` returns once each node has noticed it, which takes up to 90 s. Both must do no harm a second time |
| `restart-services <node>` | restarts `2k8s-kube-api` and the kubelet |
| `restart-host <node>` | restarts the host, and returns once commands on it work again |
| `load <node> <file>` | loads the images of a file of `docker save`, for apps with `images` |
| `crictl <node> <argument>...` | runs `crictl` there. Offline the runner sees the containers and the client pods only so |

[`tests/cluster/link-ssh.sh`](../cluster/link-ssh.sh) does it on hosts that you reach by ssh, past the core. A file names them, and the link comes back by itself after four hours. As it names no core nodes, tests of an app with images that fail are not tried there:

```sh
export HOSTS=hosts.txt SSH_OPTIONS='-i key' # a line of hosts.txt: <node> <user@address> [<port>]
go run ./tests/apps run -context test -confirm-test-cluster test -link tests/cluster/link-ssh.sh podinfo
```
