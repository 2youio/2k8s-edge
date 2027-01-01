# Tasks

## 1. Before starting

- [x] 1.1 List the tests of the image for 1.34 and 1.37 that are not conformance tests, by SIG and tag, with a dry run. Decide the rules that leave tests out. Seen: `testdata/others-v*.txt.gz`; 63, 86, 179 and 1155 tests are left in 1.34, 61, 91, 357 and 318 in 1.37
- [ ] 1.2 The time each profile takes on a runner of GitHub Actions, and the images it pulls. Seen: the images, which the runner lists; on the test builder `apps` takes 5 minutes, `network` 16, `node` 43, `storage` 21. Not yet: a runner of GitHub

## 2. The runner

- [x] 2.1 The profiles, with focus, rules, images, limits and the least number of nodes
- [x] 2.2 The report: how many tests each rule left out
- [x] 2.3 Entries of `exceptions.yaml` that hold for some profiles only: `when: always`; a test that a profile leaves out is not looked at
- [x] 2.4 Unit tests, with dry runs of both versions

## 3. Runs

- [x] 3.1 Each profile on 1.34 and 1.37. Each failure is fixed, or an exception with a reason, after the same test on core nodes. Seen: no failure but the listed exceptions; those of 1.37 pass on the core node
- [x] 3.2 The workflow `conformance` takes the profiles as an input

## 4. Docs

- [x] 4.1 `tests/conformance/README.md` and a part of `docs/conformance.md`
