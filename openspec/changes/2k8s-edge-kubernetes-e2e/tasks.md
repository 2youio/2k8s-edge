# Tasks

## 1. Before starting

- [ ] 1.1 List the tests of the image for 1.34 and 1.37 that are not conformance tests, by SIG and tag, with a dry run. Decide the rules that leave tests out
- [ ] 1.2 The time each profile takes on a runner of GitHub Actions, and the images it pulls

## 2. The runner

- [ ] 2.1 The profiles, with focus, rules, images, limits and the least number of nodes
- [ ] 2.2 The report: how many tests each rule left out
- [ ] 2.3 Entries of `exceptions.yaml` that hold for some profiles only
- [ ] 2.4 Unit tests, with dry runs of both versions

## 3. Runs

- [ ] 3.1 Each profile on 1.34 and 1.37. Each failure is fixed, or an exception with a reason, after the same test on core nodes
- [ ] 3.2 The workflow `conformance` takes the profiles as an input

## 4. Docs

- [ ] 4.1 `tests/conformance/README.md` and a part of `docs/conformance.md`
