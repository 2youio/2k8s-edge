## ADDED Requirements

### Requirement: The corpus covers what clusters commonly run
The corpus SHALL have apps of each of these areas: certificates, secrets and policy; delivery and workflows; monitoring and logs; databases and messaging; scaling and batch; devices and node agents; web apps; apps of the edge and IoT. An app
that was tried and left out SHALL be named in `docs/apps.md` with the reason.

#### Scenario: Looking an app up
- **WHEN** a user looks for an app of the corpus in `docs/apps.md`
- **THEN** they find whether it works online and offline, in which version, and with which settings

#### Scenario: App that cannot be tested
- **WHEN** an app's suite needs an account or hardware that the tests do not have
- **THEN** the app has a short test instead, or is listed as not tested, with the reason

### Requirement: The corpus is kept up to date
Each app's version SHALL be raised by a commit of its own, after a run with the new version. An app whose project has ended SHALL be removed or replaced.

#### Scenario: New version fails
- **WHEN** a new version of an app fails where the old one passed
- **THEN** the old one stays in the corpus until the failure is fixed or explained
