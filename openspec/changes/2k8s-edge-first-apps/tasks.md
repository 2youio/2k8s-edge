# Tasks

Each app: the entry, the suite where there is one, smoke, outage, its line in `docs/apps.md`. In this order, as the first ones are simplest.

## 1. Without a suite

- [ ] 1.1 Mosquitto: retained messages, and a client with a session through the outage
- [ ] 1.2 Valkey: with a replica on the other node
- [ ] 1.3 Grafana with Loki: a dashboard; logs of the outage can be found after it

## 2. With a suite

- [ ] 2.1 Prometheus Operator: no gap in what Prometheus scraped within the site during the outage but for its own restarts
- [ ] 2.2 RabbitMQ: a quorum queue needs three members; with two edge nodes, how they are placed
- [ ] 2.3 CloudNativePG: the suite's labels `smoke` and `basic` first, then what else fits. Outage with `isolationCheck` on and off: what the restart of each host does
- [ ] 2.4 Argo CD: its suite starts a part of Argo CD outside the cluster by default; find the way for one that is installed

## 3. Together

- [ ] 3.1 The workflow runs them, started by hand; how long it takes
- [ ] 3.2 What they have in common goes to the runner, before S23 adds more
