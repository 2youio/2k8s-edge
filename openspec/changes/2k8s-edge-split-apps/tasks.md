# Tasks

## 1. Before starting

- [ ] 1.1 By hand, two that should differ: cert-manager, and CloudNativePG, whose operator asks the instances for their status [i]

## 2. The runner

- [ ] 2.1 The layout `split`: the file names the controllers, the runner places them, and the report shows where each pod ran
- [ ] 2.2 What a core pod tries to reach on the edge and cannot: from the operator's log, or packets on the core's hosts

## 3. Runs

- [ ] 3.1 The apps of S20 and S22 with an operator
- [ ] 3.2 Those of S23 and S24, as they are in the corpus
- [ ] 3.3 Those that need it again, with a CNI that joins core and edge

## 4. Docs

- [ ] 4.1 The table in `docs/apps.md`, linked from `docs/requirements.md` where it says that core pods do not reach edge pods
- [ ] 4.2 If many need it: the question whether to widen D17, in the reference
