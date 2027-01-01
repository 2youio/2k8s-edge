## ADDED Requirements

### Requirement: The first apps are in the corpus
The corpus SHALL have Argo CD, Prometheus Operator, CloudNativePG, Valkey, RabbitMQ, Mosquitto, and Grafana with Loki, each with an outage test. The first three and RabbitMQ SHALL also run their project's own suite.

#### Scenario: Weekly run
- **WHEN** the weekly workflow runs
- **THEN** it has a result for each of them, online and in the outage

### Requirement: Stateful apps keep what they confirmed
For an app that stores data, the outage test SHALL write before the cut and while the link is cut, and after each step and the reconnect SHALL find every write that the app had confirmed.

#### Scenario: Written offline
- **WHEN** a client in the site writes to the database while the link is cut, the host restarts, and the link comes back
- **THEN** what was confirmed is there, and there is one primary

#### Scenario: App that stops itself
- **WHEN** an app is made to stop serving if it cannot reach the apiserver
- **THEN** `docs/apps.md` says so, with the setting that changes it and what that risks, and both settings are tested
