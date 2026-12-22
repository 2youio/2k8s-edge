## ADDED Requirements

### Requirement: The API's own Service is not filtered but replaced
The site filter SHALL NOT decide what clients see of `default/kubernetes`, in whatever site the node is and whatever turns
the filter on or off: its EndpointSlice and Endpoints have the node's own `2k8s-kube-api` as the only
endpoint, as `2k8s-edge/pod-access` says. Where that is turned off, or the Service is IPv6, the filter holds.

#### Scenario: Node in no site
- **WHEN** a client on a node in no site, which sees all endpoints, reads the EndpointSlice of `default/kubernetes`
- **THEN** it gets the node's own endpoint and none of the apiserver's
