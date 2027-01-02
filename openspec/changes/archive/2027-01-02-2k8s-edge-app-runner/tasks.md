# Tasks

## 1. Before starting

- [x] 1.1 By hand on a cluster of `run.sh --keep --with conformance`: cert-manager and its suite on the edge nodes. How it is started against a cluster that is there, what it needs beside it, and how long it takes. Seen: it takes a kubeconfig, installs Vault itself, and needs Go, git, kubectl and helm. 363 tests in about 10 minutes, without ACME, Gateway, Venafi and the external issuer
- [x] 1.2 Do volumes of kind's provisioner work on edge nodes, also after a restart of the host offline? Seen: yes, both
- [x] 1.3 Read the autonomy tests of OpenYurt for cases that the outage test lacks. OpenYurt v1.7.0: the pods of the network die, now a step

## 2. Shared code

- [x] 2.1 `tests/internal/target` and `tests/internal/exceptions`, out of `tests/conformance`. Its tests, and the profile `quick` in CI, pass as before. As `tests/internal/target` and `tests/internal/results`. `quick`: 27 of 27 on a cluster; not yet seen in CI

## 3. The runner

- [x] 3.1 The file of an app: read and checked; unknown fields and versions that are not pinned are refused
- [x] 3.2 Install, readiness, suite, smoke test; results as JUnit and a report
- [x] 3.3 The clean-up, also of a killed run. Seen: a run killed while a host restarted offline; `clean-up -run all` put the cluster back in 25 s
- [x] 3.4 The second try, and the run on core nodes. The second try seen with cert-manager; the run on core nodes in unit tests only
- [x] 3.5 `tests/cluster/link.sh`, which `run.sh` uses too
- [x] 3.6 The outage test, with the client that asks each second
- [x] 3.7 Unit tests, with a fake cluster and a fake link

## 4. The first two

- [x] 4.1 podinfo: the chart's tests, smoke, outage. Seen on 1.37: all passed
- [x] 4.2 cert-manager: suite, outage. Seen on 1.37: all passed
- [x] 4.3 An app that is broken on purpose fails: one that forgets its data, one with `imagePullPolicy: Always`. Seen: both fail, with the reason in the report, and exit code 1

## 5. CI and docs

- [x] 5.1 The workflow `apps`: weekly and by hand, a job per app, no secrets, a read-only token, results as artifacts. Seen on GitHub, started by hand: podinfo in 13 minutes, cert-manager in 23, both passed. Its weekly start is not seen yet
- [x] 5.2 `tests/apps/README.md`: how to run, and how to add an app
- [x] 5.3 `docs/apps.md`, linked from `README.md`
