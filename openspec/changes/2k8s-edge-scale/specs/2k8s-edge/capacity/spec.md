## Purpose

The edge counts that a cluster supports, and what holds at them.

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

#### Scenario: Rolling upgrade of the hubs at 1000
- **WHEN** the 2k8s-hub DaemonSet is upgraded one node at a time
- **THEN** the apiserver's request rate from edges stays under twice its steady rate

### Requirement: Hubs hold the tunnels of 10 000 edges
With three core nodes, 2k8s-hub SHALL hold tunnels of 10 000 edges, and of 10 000 with one core
node down, with each hub under 1 GiB of memory and one CPU core at steady state.

#### Scenario: Load test
- **WHEN** 10 000 simulated edges hold tunnels and each opens one stream a minute
- **THEN** every stream succeeds, and each hub stays within the budget

### Requirement: The supported edge count is measured, not assumed
The largest edge count a core size supports SHALL be the largest step of the scale test at which
every scenario keeps the SLOs, and SHALL be recorded in the reference with the run that showed it.
Up to 10 000 edges SHALL be tested.

#### Scenario: Step fails
- **WHEN** the 5000 step breaks an SLO
- **THEN** the supported count stays at the last passing step, and the reference names the bottleneck and the decision taken
