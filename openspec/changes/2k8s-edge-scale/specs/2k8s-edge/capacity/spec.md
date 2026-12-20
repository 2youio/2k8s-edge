## ADDED Requirements

### Requirement: 1000 edges on three core nodes
A cluster with three core nodes of the default size SHALL hold 1000 edge nodes with the full set
of edge DaemonSets. At that size, the apiserver's mutating requests SHALL have p99 under 1 s and
its list requests p99 under 30 s.

#### Scenario: Steady state at 1000
- **WHEN** 1000 simulated edges have run for an hour
- **THEN** the latency SLOs hold, and every edge has a tunnel and is Ready

#### Scenario: Hub restart at 1000
- **WHEN** a 2k8s-hub holding a third of the 1000 edges is restarted
- **THEN** every edge has a tunnel again within 2 minutes, and the SLOs hold throughout

### Requirement: The supported edge count is measured, not assumed
The largest edge count a core size supports SHALL be the largest step of the scale test at which
every scenario keeps the SLOs, and SHALL be recorded in the reference with the run that showed it.
Up to 10 000 edges SHALL be tested.

#### Scenario: Step fails
- **WHEN** the 5000 step breaks an SLO
- **THEN** the supported count stays at the last passing step, and the reference names the bottleneck and the decision taken
