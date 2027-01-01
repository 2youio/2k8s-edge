# Tasks

## 1. Before starting

- [ ] 1.1 By hand on a cluster of `run.sh --keep --with conformance`: cert-manager and its suite on the edge nodes. How it is started against a cluster that is there, what it needs beside it, and how long it takes
- [ ] 1.2 Do volumes of kind's provisioner work on edge nodes, also after a restart of the host offline?
- [ ] 1.3 Read the autonomy tests of KubeEdge and OpenYurt for cases that the outage test lacks

## 2. Shared code

- [ ] 2.1 `tests/internal/target` and `tests/internal/exceptions`, out of `tests/conformance`. Its tests, and the profile `quick` in CI, pass as before

## 3. The runner

- [ ] 3.1 The file of an app: read and checked; unknown fields and versions that are not pinned are refused
- [ ] 3.2 Install, readiness, suite, smoke test; results as JUnit and a report
- [ ] 3.3 The clean-up, also of a killed run
- [ ] 3.4 The second try, and the run on core nodes
- [ ] 3.5 `tests/cluster/link.sh`, which `run.sh` uses too
- [ ] 3.6 The outage test, with the client that asks each second
- [ ] 3.7 Unit tests, with a fake cluster and a fake link

## 4. The first two

- [ ] 4.1 podinfo: the chart's tests, smoke, outage
- [ ] 4.2 cert-manager: suite, outage
- [ ] 4.3 An app that is broken on purpose fails: one that forgets its data, one with `imagePullPolicy: Always`

## 5. CI and docs

- [ ] 5.1 The workflow `apps`: weekly and by hand, a job per app, no secrets, a read-only token, results as artifacts
- [ ] 5.2 `tests/apps/README.md`: how to run, and how to add an app
- [ ] 5.3 `docs/apps.md`, linked from `README.md`
