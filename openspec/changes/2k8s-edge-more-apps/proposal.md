# Proposal

Stage S23 of `openspec/reference/2k8s-edge/README.md` (R7, R14; decision D7, and T1 to T6 of [the app tests](../../reference/app-tests/README.md)). Needs S22.

## Why

The first apps show what is wrong in general. The others show the rest, and answer the question that users ask: does mine work?

## What Changes

- Entries for all apps that the [corpus](../../reference/app-tests/README.md#the-corpus) gives to S23: certificates and policy, delivery, monitoring, databases and messaging, scaling and batch, devices, popular apps.
- They come area by area, and each area is useful without the next.
- The weekly workflow is split over the week if all do not fit into one night.

## Capabilities

### Modified Capabilities

- `2k8s-edge/app-compatibility`: the corpus and how it is kept.

## Impact

- `tests/apps/corpus/`, the workflow's list, docs.
