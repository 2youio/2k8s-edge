# Tasks

Each app: the entry, the ways that the corpus names, its line in `docs/apps.md`. A suite that turns out not to run against a cluster that is there gives way to a short test.

## 1. Certificates, secrets, policy

- [ ] 1.1 Vault, External Secrets, Secrets Store CSI driver
- [ ] 1.2 Kyverno, Gatekeeper. During an outage their webhooks on the edge block writes on the core: what each does by default goes into the docs
- [ ] 1.3 Reloader, Trivy operator

## 2. Databases and messaging

- [ ] 2.1 Zalando's PostgreSQL operator, with `failsafe_mode` on and off
- [ ] 2.2 Percona's operators for MySQL, PostgreSQL and MongoDB
- [ ] 2.3 Redis operator, MariaDB, MySQL and MongoDB operators
- [ ] 2.4 NATS with NACK

## 3. Delivery and workflows

- [ ] 3.1 Tekton, Argo Workflows, Argo Rollouts, Crossplane
- [ ] 3.2 Flux, Jenkins, Harbor
- [ ] 3.3 GitHub's runner controller, as far as it goes without an account

## 4. Monitoring and logs

- [ ] 4.1 kube-prometheus, metrics-server, VictoriaMetrics operator
- [ ] 4.2 OpenTelemetry operator
- [ ] 4.3 Fluent Bit and Vector: the logs of an outage arrive after it, each once

## 5. Scaling, batch, devices

- [ ] 5.1 KEDA with the scalers that need no cloud
- [ ] 5.2 Kueue, JobSet, Volcano, Spark operator
- [ ] 5.3 OpenKruise, Descheduler
- [ ] 5.4 Node Feature Discovery, DRA example driver, node-problem-detector

## 6. Popular apps, and apps of the edge

- [ ] 6.1 Online Boutique, WordPress with MySQL, Nextcloud
- [ ] 6.2 EMQX, Node-RED, Home Assistant, InfluxDB, Frigate with a recorded video
- [ ] 6.3 An S3 store, Ollama with a small model
- [ ] 6.4 Traefik, local-path-provisioner

## 7. Together

- [ ] 7.1 The workflow: which apps on which day, and how long each takes
