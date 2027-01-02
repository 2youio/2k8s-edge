## ADDED Requirements

### Requirement: Apps that need real machines are tried on them
The cluster tests SHALL be able to make edge nodes as virtual machines with a disk of their own. An app that needs such nodes SHALL say so in its file, and SHALL be reported as not run elsewhere, not as passed or failed.

#### Scenario: Storage system
- **WHEN** Longhorn runs on edge nodes that are virtual machines, and one of them restarts during an outage
- **THEN** a pod on the other node goes on using its volume, and after the restart the volume has all that was confirmed

#### Scenario: On GitHub's runners
- **WHEN** the workflow `apps` comes to an app that needs real machines
- **THEN** it leaves it out, and `docs/apps.md` says when it was last run, and where

### Requirement: NetworkPolicies hold on the edge
With a CNI that enforces NetworkPolicy, the upstream tests of NetworkPolicy SHALL pass on edge nodes of one site, and the policies SHALL go on to hold during an outage, also after a restart of the host.

#### Scenario: Restart during an outage
- **WHEN** a host restarts while the link is cut, and a policy forbids traffic to one of its pods
- **THEN** that traffic is refused from the time the pod answers at all
