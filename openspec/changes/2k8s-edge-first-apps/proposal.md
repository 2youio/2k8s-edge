# Proposal

Stage S22 of `openspec/reference/2k8s-edge/README.md` (R7, R14; decision D7, and T1 to T6 of [the app tests](../../reference/app-tests/README.md)). Needs S20.

## Why

Seven apps that many clusters have, and that differ in what they ask of an edge node. If something general is wrong, they show it before the other forty cost work.

| App | What it stands for |
|---|---|
| Argo CD | long watches on everything, many CRDs, its own API server |
| Prometheus Operator | large lists, scraping, a StatefulSet with a volume |
| CloudNativePG | instances that talk to the API themselves, and stop themselves when cut off |
| Valkey | a plain StatefulSet without an operator |
| RabbitMQ | a cluster that finds its members through the API or DNS |
| Mosquitto | the usual app of an edge: small, one pod, must always answer |
| Grafana with Loki | a web app with a database file, and logs written all the time |

## What Changes

- Entries of `tests/apps` for the seven, each with an outage test, and with the project's suite for the first three and RabbitMQ.
- `docs/apps.md` says for each what works offline, and with which settings.

## Capabilities

### Modified Capabilities

- `2k8s-edge/app-compatibility`: the first apps, and stateful apps in an outage.

## Impact

- `tests/apps/corpus/`, the workflow's list, docs. Fixes of 2k8s-edge that come out of it are changes of their own if they change a spec.
