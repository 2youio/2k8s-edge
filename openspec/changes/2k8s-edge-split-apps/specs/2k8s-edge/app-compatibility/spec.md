## ADDED Requirements

### Requirement: It is known which operators can stay on the core
For each app of the corpus with an operator, the runner SHALL be able to place the operator on core nodes and what it manages on edge nodes. `docs/apps.md` SHALL say whether that works, works in part, or needs
pods of the core to reach pods of the edge, and for the last two what fails.

#### Scenario: Operator that only uses the API
- **WHEN** an operator on the core needs nothing but the API
- **THEN** the app is installed, changed and removed on the edge, and the table says that it works

#### Scenario: Operator that calls its pods
- **WHEN** an operator on the core opens connections to its pods on the edge
- **THEN** the table says that it needs a network that joins them, and names the port and what it is for

#### Scenario: Outage
- **WHEN** the link is cut and comes back in this layout
- **THEN** the app's parts on the edge serve as in the other layout, and the operator neither replaced nor deleted them
