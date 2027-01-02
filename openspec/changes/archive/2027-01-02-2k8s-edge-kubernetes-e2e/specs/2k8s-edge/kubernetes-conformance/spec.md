## ADDED Requirements

### Requirement: Kubernetes' other tests run on the edge too
The runner SHALL have the profiles `apps`, `network`, `node` and `storage`, each with the upstream tests of that SIG that are not conformance tests. The requirements on placement, the clean-up, exceptions and
comparison SHALL hold for them as for conformance. A test that a profile leaves out SHALL be so by a rule or an entry that states the reason.

#### Scenario: Profile of a SIG
- **WHEN** the runner is started with the profile `storage`
- **THEN** it runs the storage tests that are not conformance tests, on the edge nodes only, and reports them

#### Scenario: Test that needs what the cluster lacks
- **WHEN** a test needs a cloud provider, ssh to the nodes or a feature gate that is off
- **THEN** the profile leaves it out, and the report says how many tests were left out by which rule

#### Scenario: Kept apart from conformance
- **WHEN** a test of these profiles fails
- **THEN** no document counts it among the conformance tests
