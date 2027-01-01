# Conformance results

The Kubernetes project marks the tests that every cluster must pass with `[Conformance]`. Here are the results of
all of them with [the test pods](#where-the-test-pods-ran) on 2k8s-edge nodes.

| | Kubernetes 1.34.11 | Kubernetes 1.37.0 |
|---|---|---|
| Tests | 424 | 462 |
| **Passed, with the defaults** | **422** | **456** |
| Failed, listed exception (`generation` of a pod) | 2 | 6 |
| Not run | 0 | 0 |
| **Passed, with `autonomySeconds: 300`** | **all 424** | **all 462** |

This is not the Certified Kubernetes mark, which is given to whole distributions that pass every test.

## How they were run

- On 2026-12-29, release [26.12.0-rc6](https://github.com/2youio/2k8s-edge/releases/tag/v26.12.0-rc6). Its
  `conformance-26.12.0-rc6.tar.gz` has the reports, JUnit files and logs of all six runs. Every release has such a file.
- With `autonomySeconds: 300` only the tests that may run beside others, 395 and 433. The other 29 of each version, which run
  one at a time, were run with the defaults only, and all passed.
- With the upstream image `registry.k8s.io/conformance` of the cluster's own version, unchanged.
- On a test cluster in Docker made by kind, with one control plane node and two edge nodes in one site. The core cannot dial
  the edge nodes. The two have routes to each other's pods, which stand for a CNI that connects them.
- With site-local endpoints on, and the core's way to edge pods (`pod-ranges`) on.
- The runner takes the taint `node-role.kubernetes.io/edge` off for the run, as the tests' pods do not tolerate it.

To run them again, start the workflow `conformance`, or see [tests/conformance](../tests/conformance/README.md).

## Where the test pods ran

On the two edge nodes, and none on the control plane node:

| Pods, 26.12.0-rc6 | edge-1 | edge-2 | Other nodes |
|---|---|---|---|
| 1.34, with the defaults | 239 | 253 | 0 |
| 1.34, `autonomySeconds: 300` | 262 | 223 | 0 |
| 1.34, tests that run one at a time | 182 | 181 | 0 |
| 1.37, with the defaults | 245 | 278 | 0 |
| 1.37, `autonomySeconds: 300` | 252 | 287 | 0 |
| 1.37, tests that run one at a time | 174 | 189 | 0 |

The runner puts a taint on every node that is not under test, and watches that it stays. It also records the node of each
test pod: `podsByNode` in `run.json`, and `elsewhere` for pods on nodes that are not under test, which no run has.

Not in these numbers:

- the suite itself, one pod on the control plane node: it is a client of the API;
- pods that a test makes in a namespace that is not its own, such as `kube-system`.

Some tests only use the API and start no pod, such as those of FlowSchemas. They say little about an edge node.

## Why tests fail

> Ephemeral Containers will start an ephemeral container in an existing pod<br>
> Ephemeral Containers should update the ephemeral containers in an existing pod<br>
> Pod InPlace Resize Container resize pod via the replace endpoint (1.37)<br>
> Pod Generation pod generation should start at 1 and increment per update (1.37)<br>
> Pod Generation custom-set generation on new pods and graceful delete (1.37)<br>
> Pod Generation issue 500 podspec updates and verify generation and observedGeneration eventually converge (1.37)

Each expects a `metadata.generation` and finds one more: 2 for 1, 501 for 500. The apiserver counts changes of a pod's
spec, and `2k8s-hub` makes one: once a pod is bound to an edge node, the hub lets it tolerate the taints of a lost node, so that it is not
evicted while the node is offline. The ephemeral containers and the resize are not what fails.

It matters to a client that expects a new pod to have generation 1 rather than comparing `generation` with
`observedGeneration`. The edit stays the default, as pods need it to live through an outage. A pod can opt out
with the label or annotation `edge.2you.io/autonomy: "false"`. With `autonomySeconds: 300` on the `Site`, or
`edge.2you.io/autonomy-seconds=300` on the node, the hub leaves ordinary pods alone and all tests pass: Kubernetes then evicts
them after 5 minutes offline, as anywhere.

## Kubernetes' other tests

The suite has many more tests than those marked `[Conformance]`. These are the others of four groups, all passed but for listed exceptions:

| Profile | Kubernetes | Passed | Failed | Failed, excepted | Left out by the test itself |
|---|---|---|---|---|---|
| `apps` | 1.34.11 | 56 | 0 | 0 | 3 |
| `network` | 1.34.11 | 75 | 0 | 2 | 9 |
| `node` | 1.34.11 | 157 | 0 | 11 | 10 |
| `storage` | 1.34.11 | 266 | 0 | 0 | 889 |
| `apps` | 1.37.0 | 61 | 0 | 0 | 0 |
| `network` | 1.37.0 | 80 | 0 | 2 | 9 |
| `node` | 1.37.0 | 343 | 0 | 8 | 5 |
| `storage` | 1.37.0 | 306 | 0 | 0 | 12 |

On 2027-01-02, with a build of `main` and its defaults, on a test cluster as above.

**Failed, and why:**

- Up to five tests of a pod's `generation`, as [above](#why-tests-fail).
- Seven tests that call the kubelet at port 10250. The kubelets of edge nodes listen at 10450, so that the core's way to them
  [needs one rule for all](requirements.md). A client that takes the port from the Node, as the apiserver does, is not affected:
  > Proxy version v1 should proxy logs on node with explicit kubelet port using proxy subresource<br>
  > Pods Extended Delete Grace Period should be submitted and removed<br>
  > PreStop graceful pod terminated should wait until preStop hook completes the process<br>
  > KubeletFineGrainedAuthz, three tests of `/healthz`<br>
  > kubelet Clean up pods on node kubelet should be able to delete 10 pods per node in 1m0s
- One test that reads from a pod on the host's network through the apiserver's proxy. Behind NAT the core has no way to the node's own address:
  > DNS HostNetwork should resolve DNS of partial qualified names for services on hostNetwork pods with dnsPolicy: ClusterFirstWithHostNet

Those that failed in 1.37 passed on the core node of the same cluster.

In `node`, two test pods of each run were on the control plane node, where their test had bound them.

**Not run:** tests of Windows, clouds, IPv6, NetworkPolicy, load balancers, SELinux and others that this test cluster has nothing for, those that must run
alone, and in `storage` the slow ones. The rules are in [sigs.go](../tests/conformance/sigs.go). Tests may also leave themselves out: most of those of
`storage` in 1.34 are combinations that a volume driver does not support.

## Results by group

With the defaults.

| Passed | v1.34.11 | v1.37.0 |
|---|---|---|
| sig-api-machinery | 95 of 95 | 100 of 100 |
| sig-apps | 60 of 60 | 60 of 60 |
| sig-architecture | 1 of 1 | 1 of 1 |
| sig-auth | 10 of 10 | 27 of 27 |
| sig-cli | 17 of 17 | 17 of 17 |
| sig-instrumentation | 4 of 4 | 4 of 4 |
| sig-network | 45 of 45 | 47 of 47 |
| sig-node | 89 of 91 | 98 of 104 |
| sig-scheduling | 11 of 11 | 11 of 11 |
| sig-storage | 90 of 90 | 91 of 91 |

### sig-api-machinery

| Test | v1.34.11 | v1.37.0 |
|---|---|---|
| API priority and fairness should support FlowSchema API operations | passed | passed |
| API priority and fairness should support PriorityLevelConfiguration API operations | passed | passed |
| AdmissionWebhook listing mutating webhooks should work | passed | passed |
| AdmissionWebhook listing validating webhooks should work | passed | passed |
| AdmissionWebhook patching/updating a mutating webhook should work | passed | passed |
| AdmissionWebhook patching/updating a validating webhook should work | passed | passed |
| AdmissionWebhook should be able to create and update mutating webhook configurations with match conditions | passed | passed |
| AdmissionWebhook should be able to create and update validating webhook configurations with match conditions | passed | passed |
| AdmissionWebhook should be able to deny attaching pod | passed | passed |
| AdmissionWebhook should be able to deny custom resource creation, update and deletion | passed | passed |
| AdmissionWebhook should be able to deny pod and configmap creation | passed | passed |
| AdmissionWebhook should deny crd creation | passed | passed |
| AdmissionWebhook should honor timeout | passed | passed |
| AdmissionWebhook should include webhook resources in discovery documents | passed | passed |
| AdmissionWebhook should mutate configmap | passed | passed |
| AdmissionWebhook should mutate custom resource | passed | passed |
| AdmissionWebhook should mutate custom resource with different stored version | passed | passed |
| AdmissionWebhook should mutate custom resource with pruning | passed | passed |
| AdmissionWebhook should mutate everything except 'skip-me' configmaps | passed | passed |
| AdmissionWebhook should mutate pod and apply defaults after mutation | passed | passed |
| AdmissionWebhook should not be able to mutate or prevent deletion of webhook configuration objects | passed | passed |
| AdmissionWebhook should reject mutating webhook configurations with invalid match conditions | passed | passed |
| AdmissionWebhook should reject validating webhook configurations with invalid match conditions | passed | passed |
| AdmissionWebhook should unconditionally reject operations on fail closed webhook | passed | passed |
| AggregatedDiscovery should support aggregated discovery interface | passed | passed |
| AggregatedDiscovery should support aggregated discovery interface for CRDs | passed | passed |
| AggregatedDiscovery should support raw aggregated discovery endpoint Accept headers | passed | passed |
| AggregatedDiscovery should support raw aggregated discovery request for CRDs | passed | passed |
| Aggregator Should be able to support the 1.17 Sample API Server using the current Aggregator | passed | passed |
| CustomResourceConversionWebhook should be able to convert a non homogeneous list of CRs | passed | passed |
| CustomResourceConversionWebhook should be able to convert from CR v1 to CR v2 | passed | passed |
| CustomResourceDefinition Watch CustomResourceDefinition Watch watch on custom resource definition objects | passed | passed |
| CustomResourceDefinition resources Simple CustomResourceDefinition creating/deleting custom resource definition objects works | passed | passed |
| CustomResourceDefinition resources Simple CustomResourceDefinition getting/updating/patching custom resource definition status sub-resource works | passed | passed |
| CustomResourceDefinition resources Simple CustomResourceDefinition listing custom resource definition objects works | passed | passed |
| CustomResourceDefinition resources custom resource defaulting for requests and from storage works | passed | passed |
| CustomResourceDefinition resources should include custom resource definition resources in discovery documents | passed | passed |
| CustomResourceFieldSelectors CustomResourceFieldSelectors MUST list and watch custom resources matching the field selector | passed | passed |
| CustomResourcePublishOpenAPI removes definition from spec when one version gets changed to not be served | passed | passed |
| CustomResourcePublishOpenAPI updates the published spec when one version gets renamed | passed | passed |
| CustomResourcePublishOpenAPI works for CRD preserving unknown fields at the schema root | passed | passed |
| CustomResourcePublishOpenAPI works for CRD preserving unknown fields in an embedded object | passed | passed |
| CustomResourcePublishOpenAPI works for CRD with validation schema | passed | passed |
| CustomResourcePublishOpenAPI works for CRD without validation schema | passed | passed |
| CustomResourcePublishOpenAPI works for multiple CRDs of different groups | passed | passed |
| CustomResourcePublishOpenAPI works for multiple CRDs of same group and version but different kinds | passed | passed |
| CustomResourcePublishOpenAPI works for multiple CRDs of same group but different versions | passed | passed |
| Discovery should locate the groupVersion and a resource within each APIGroup | passed | passed |
| Discovery should validate PreferredVersion for each APIGroup | passed | passed |
| FieldValidation should create/apply a CR with unknown fields for CRD with no validation schema | passed | passed |
| FieldValidation should create/apply a valid CR for CRD with validation schema | passed | passed |
| FieldValidation should create/apply an invalid CR with extra properties for CRD with validation schema | passed | passed |
| FieldValidation should detect duplicates in a CR when preserving unknown fields | passed | passed |
| FieldValidation should detect unknown and duplicate fields of a typed object | passed | passed |
| FieldValidation should detect unknown metadata fields in both the root and embedded object of a CR | passed | passed |
| FieldValidation should detect unknown metadata fields of a typed object | passed | passed |
| Garbage collector should delete RS created by deployment when not orphaning | passed | passed |
| Garbage collector should delete pods created by rc when not orphaning | passed | passed |
| Garbage collector should keep the rc around until all its pods are deleted if the deleteOptions says so | passed | passed |
| Garbage collector should not be blocked by dependency circle | passed | passed |
| Garbage collector should not delete dependents that have both valid owner and owner that's waiting for dependents to be deleted | passed | passed |
| Garbage collector should orphan RS created by deployment when deleteOptions.PropagationPolicy is Orphan | passed | passed |
| Garbage collector should orphan pods created by rc if delete options say so | passed | passed |
| MutatingAdmissionPolicy should mutate a Deployment | – | passed |
| MutatingAdmissionPolicy should mutate a Deployment with annotations | – | passed |
| MutatingAdmissionPolicy should support MutatingAdmissionPolicy API operations | – | passed |
| MutatingAdmissionPolicy should support MutatingAdmissionPolicyBinding API operations | – | passed |
| Namespaces should apply a finalizer to a Namespace | passed | passed |
| Namespaces should apply an update to a Namespace | passed | passed |
| Namespaces should apply changes to a namespace status | passed | passed |
| Namespaces should ensure that all pods are removed when a namespace is deleted | passed | passed |
| Namespaces should ensure that all services are removed when a namespace is deleted | passed | passed |
| Namespaces should patch a Namespace | passed | passed |
| OrderedNamespaceDeletion namespace deletion should delete pod first | passed | passed |
| ResourceQuota should apply changes to a resourcequota status | passed | passed |
| ResourceQuota should be able to update and delete ResourceQuota. | passed | passed |
| ResourceQuota should create a ResourceQuota and capture the life of a configMap. | passed | passed |
| ResourceQuota should create a ResourceQuota and capture the life of a pod. | passed | passed |
| ResourceQuota should create a ResourceQuota and capture the life of a replica set. | passed | passed |
| ResourceQuota should create a ResourceQuota and capture the life of a replication controller. | passed | passed |
| ResourceQuota should create a ResourceQuota and capture the life of a secret. | passed | passed |
| ResourceQuota should create a ResourceQuota and capture the life of a service. | passed | passed |
| ResourceQuota should create a ResourceQuota and ensure its status is promptly calculated. | passed | passed |
| ResourceQuota should manage the lifecycle of a ResourceQuota | passed | passed |
| ResourceQuota should verify ResourceQuota with best effort scope. | passed | passed |
| ResourceQuota should verify ResourceQuota with terminating scopes. | passed | passed |
| Servers with support for API chunking should return chunks of results for list calls | passed | passed |
| Servers with support for API chunking should support continue listing from the last key if the original version has been compacted away, though the list is inconsistent | passed | passed |
| Servers with support for Table transformation should return a 406 for a backend which does not implement metadata | passed | passed |
| StorageVersionMigration CRUD Tests storagemigration.k8s.io/v1 StorageVersionMigration | – | passed |
| ValidatingAdmissionPolicy should allow expressions to refer variables. | passed | passed |
| ValidatingAdmissionPolicy should support ValidatingAdmissionPolicy API operations | passed | passed |
| ValidatingAdmissionPolicy should support ValidatingAdmissionPolicyBinding API operations | passed | passed |
| ValidatingAdmissionPolicy should validate against a Deployment | passed | passed |
| Watchers should be able to restart watching from the last resource version observed by the previous watch | passed | passed |
| Watchers should be able to start watching from a specific resource version | passed | passed |
| Watchers should observe add, update, and delete watch notifications on configmaps | passed | passed |
| Watchers should observe an object deletion if it stops meeting the requirements of the selector | passed | passed |
| Watchers should receive events on concurrent watches in same order | passed | passed |
| server version should find the server version | passed | passed |

### sig-apps

| Test | v1.34.11 | v1.37.0 |
|---|---|---|
| ControllerRevision should manage the lifecycle of a ControllerRevision | passed | passed |
| CronJob should not schedule jobs when suspended | passed | passed |
| CronJob should not schedule new jobs when ForbidConcurrent | passed | passed |
| CronJob should replace jobs when ReplaceConcurrent | passed | passed |
| CronJob should schedule multiple jobs concurrently | passed | passed |
| CronJob should support CronJob API operations | passed | passed |
| Daemon set should list and delete a collection of DaemonSets | passed | passed |
| Daemon set should retry creating failed daemon pods | passed | passed |
| Daemon set should rollback without unnecessary restarts | passed | passed |
| Daemon set should run and stop complex daemon | passed | passed |
| Daemon set should run and stop simple daemon | passed | passed |
| Daemon set should update pod when spec was updated and update strategy is RollingUpdate | passed | passed |
| Daemon set should verify changes to a daemon set status | passed | passed |
| Deployment Deployment should have a working scale subresource | passed | passed |
| Deployment RecreateDeployment should delete old pods and create new ones | passed | passed |
| Deployment RollingUpdateDeployment should delete old pods and create new ones | passed | passed |
| Deployment deployment should delete old replica sets | passed | passed |
| Deployment deployment should support proportional scaling | passed | passed |
| Deployment deployment should support rollover | passed | passed |
| Deployment should run the lifecycle of a Deployment | passed | passed |
| Deployment should validate Deployment Status endpoints | passed | passed |
| DisruptionController Listing PodDisruptionBudgets for all namespaces should list and delete a collection of PodDisruptionBudgets | passed | passed |
| DisruptionController should block an eviction until the PDB is updated to allow it | passed | passed |
| DisruptionController should create a PodDisruptionBudget | passed | passed |
| DisruptionController should observe PodDisruptionBudget status updated | passed | passed |
| DisruptionController should update/patch PodDisruptionBudget status | passed | passed |
| Job should adopt matching orphans and release non-matching pods | passed | passed |
| Job should allow to use a pod failure policy to ignore failure matching on DisruptionTarget condition | passed | passed |
| Job should allow to use the pod failure policy on exit code to fail the job early | passed | passed |
| Job should apply changes to a job status | passed | passed |
| Job should create pods for an Indexed job with completion indexes and specified hostname | passed | passed |
| Job should delete a job | passed | passed |
| Job should execute all indexes despite some failing when using backoffLimitPerIndex | passed | passed |
| Job should manage the lifecycle of a job | passed | passed |
| Job should mark indexes as failed when the FailIndex action is matched in podFailurePolicy | passed | passed |
| Job should run a job to completion when tasks sometimes fail and are locally restarted | passed | passed |
| Job should terminate job execution when the number of failed indexes exceeds maxFailedIndexes | passed | passed |
| Job with successPolicy should succeeded when all indexes succeeded | passed | passed |
| Job with successPolicy succeededCount rule should succeeded even when some indexes remain pending | passed | passed |
| Job with successPolicy succeededIndexes rule should succeeded even when some indexes remain pending | passed | passed |
| ReplicaSet Replace and Patch tests | passed | passed |
| ReplicaSet Replicaset should have a working scale subresource | passed | passed |
| ReplicaSet should adopt matching pods on creation and release no longer matching pods | passed | passed |
| ReplicaSet should list and delete a collection of ReplicaSets | passed | passed |
| ReplicaSet should serve a basic image on each replica with a public image | passed | passed |
| ReplicaSet should validate Replicaset Status endpoints | passed | passed |
| ReplicationController should adopt matching pods on creation | passed | passed |
| ReplicationController should get and update a ReplicationController scale | passed | passed |
| ReplicationController should release no longer matching pods | passed | passed |
| ReplicationController should serve a basic image on each replica with a public image | passed | passed |
| ReplicationController should surface a failure condition on a common issue like exceeded quota | passed | passed |
| ReplicationController should test the lifecycle of a ReplicationController | passed | passed |
| StatefulSet Basic StatefulSet functionality Burst scaling should run to completion even with unhealthy pods | passed | passed |
| StatefulSet Basic StatefulSet functionality Scaling should happen in predictable order and halt if any stateful pod is unhealthy | passed | passed |
| StatefulSet Basic StatefulSet functionality Should recreate evicted statefulset | passed | passed |
| StatefulSet Basic StatefulSet functionality should have a working scale subresource | passed | passed |
| StatefulSet Basic StatefulSet functionality should list, patch and delete a collection of StatefulSets | passed | passed |
| StatefulSet Basic StatefulSet functionality should perform canary updates and phased rolling updates of template modifications | passed | passed |
| StatefulSet Basic StatefulSet functionality should perform rolling updates and roll backs of template modifications | passed | passed |
| StatefulSet Basic StatefulSet functionality should validate Statefulset Status endpoints | passed | passed |

### sig-architecture

| Test | v1.34.11 | v1.37.0 |
|---|---|---|
| Conformance Tests should have at least two untainted nodes | passed | passed |

### sig-auth

| Test | v1.34.11 | v1.37.0 |
|---|---|---|
| CRUD Tests certificates.k8s.io/v1 ClusterTrustBundles | – | passed |
| Certificates API should support CSR API operations | passed | passed |
| PodCertificateRequest API should support PodCertificateRequest API operations | – | passed |
| Projected PodCertificate MaxExpirationSeconds validations should issue certificate with default life time (24h) when MaxExpirationSeconds is not set | – | passed |
| Projected PodCertificate MaxExpirationSeconds validations should issue certificate with specified duration (1h) when MaxExpirationSeconds is set | – | passed |
| Projected PodCertificate MaxExpirationSeconds validations should reject pod creation when MaxExpirationSeconds exceeds maximum (91d) | – | passed |
| Projected PodCertificate MaxExpirationSeconds validations should reject pod creation when MaxExpirationSeconds is less than minimum (1h) | – | passed |
| Projected PodCertificate should allow server and client pods to establish an mTLS connection | – | passed |
| Projected PodCertificate should honor UserAnnotations for SPIFFE URI path | – | passed |
| ServiceAccounts ServiceAccountIssuerDiscovery should support OIDC discovery of service account issuer | passed | passed |
| ServiceAccounts should allow opting out of API token automount | passed | passed |
| ServiceAccounts should create a serviceAccountToken and ensure a successful TokenReview | passed | passed |
| ServiceAccounts should guarantee kube-root-ca.crt exist in any namespace | passed | passed |
| ServiceAccounts should mount an API token into pods | passed | passed |
| ServiceAccounts should mount projected service account token | passed | passed |
| ServiceAccounts should run through the lifecycle of a ServiceAccount | passed | passed |
| ServiceAccounts should update a ServiceAccount | passed | passed |
| SubjectReview should support SubjectReview API operations | passed | passed |
| should be able to mount a big number (>100) of CTBs | – | passed |
| should be able to mount a single ClusterTrustBundle by name | – | passed |
| should be able to specify multiple CTB volumes | – | passed |
| should be capable to mount multiple trust bundles by signer+labels can combine all signer CTBs with an empty label selector | – | passed |
| should be capable to mount multiple trust bundles by signer+labels can combine multiple CTBs with signer name and label selector | – | passed |
| should be capable to mount multiple trust bundles by signer+labels should start if only signer name and explicit label selector matches nothing + optional=true | – | passed |
| should be capable to mount multiple trust bundles by signer+labels should start if only signer name and nil label selector + optional=true | – | passed |
| should prevent a pod from starting if: sets optional=false and no trust bundle matches query | – | passed |
| should prevent a pod from starting if: sets optional=false and the configured CTB does not exist | – | passed |

### sig-cli

| Test | v1.34.11 | v1.37.0 |
|---|---|---|
| Kubectl client Guestbook application should create and stop a working application | passed | passed |
| Kubectl client Kubectl api-versions should check if v1 is in available api versions | passed | passed |
| Kubectl client Kubectl cluster-info should check if Kubernetes control plane services is included in cluster-info | passed | passed |
| Kubectl client Kubectl describe should check if kubectl describe prints relevant information for rc and pods | passed | passed |
| Kubectl client Kubectl diff should check if kubectl diff finds a difference for Deployments | passed | passed |
| Kubectl client Kubectl expose should create services for rc | passed | passed |
| Kubectl client Kubectl label should update the label on a resource | passed | passed |
| Kubectl client Kubectl patch should add annotations for pods in rc | passed | passed |
| Kubectl client Kubectl replace should update a single-container pod's image | passed | passed |
| Kubectl client Kubectl run pod should create a pod from an image when restart is Never | passed | passed |
| Kubectl client Kubectl server-side dry-run should check if kubectl can dry-run update Pods | passed | passed |
| Kubectl client Kubectl version should check is all data is printed | passed | passed |
| Kubectl client Proxy server should support --unix-socket=/path | passed | passed |
| Kubectl client Proxy server should support proxy with --port 0 | passed | passed |
| Kubectl client Update Demo should create and stop a replication controller | passed | passed |
| Kubectl client Update Demo should scale a replication controller | passed | passed |
| Kubectl logs logs should be able to retrieve and filter logs | passed | passed |

### sig-instrumentation

| Test | v1.34.11 | v1.37.0 |
|---|---|---|
| Events API should delete a collection of events | passed | passed |
| Events API should ensure that an event can be fetched, patched, deleted, and listed | passed | passed |
| Events should delete a collection of events | passed | passed |
| Events should manage the lifecycle of an event | passed | passed |

### sig-network

| Test | v1.34.11 | v1.37.0 |
|---|---|---|
| API Server should have Endpoints and EndpointSlices pointing to API Server | – | passed |
| API Server should provide secure master service | – | passed |
| DNS should provide /etc/hosts entries for the cluster | passed | passed |
| DNS should provide DNS for ExternalName services | passed | passed |
| DNS should provide DNS for pods for Hostname | passed | passed |
| DNS should provide DNS for pods for Subdomain | passed | passed |
| DNS should provide DNS for services | passed | passed |
| DNS should provide DNS for the cluster | passed | passed |
| DNS should resolve DNS of partial qualified names for services | passed | passed |
| DNS should support configurable pod DNS nameservers | passed | passed |
| EndpointSlice should create Endpoints and EndpointSlices for Pods matching a Service | passed | passed |
| EndpointSlice should create and delete EndpointSlices for a Service with a selector that matches no pods | – | passed |
| EndpointSlice should create and delete Endpoints and EndpointSlices for a Service with a selector specified | passed | – |
| EndpointSlice should have Endpoints and EndpointSlices pointing to API Server | passed | – |
| EndpointSlice should support a Service with multiple endpoint IPs specified in multiple EndpointSlices | passed | passed |
| EndpointSlice should support a Service with multiple ports specified in multiple EndpointSlices | passed | passed |
| EndpointSlice should support creating EndpointSlice API operations | passed | passed |
| EndpointSliceMirroring should mirror a custom Endpoints resource through create update and delete | passed | passed |
| Endpoints should test the lifecycle of an Endpoint | – | passed |
| EndpointsController should create Endpoints for Pods matching a Service | – | passed |
| EndpointsController should create and delete Endpoints for a Service with a selector that matches no pods | – | passed |
| HostPort validates that there is no conflict between pods with same hostPort but different hostIP and protocol | passed | passed |
| Ingress API should support creating Ingress API operations | passed | passed |
| IngressClass API should support creating IngressClass API operations | passed | passed |
| Networking Granular Checks: Pods should function for intra-pod communication: http | passed | passed |
| Networking Granular Checks: Pods should function for intra-pod communication: udp | passed | passed |
| Networking Granular Checks: Pods should function for node-pod communication: http | passed | passed |
| Networking Granular Checks: Pods should function for node-pod communication: udp | passed | passed |
| Proxy version v1 A set of valid responses are returned for both pod and service Proxy | passed | passed |
| Proxy version v1 A set of valid responses are returned for both pod and service ProxyWithPath | passed | passed |
| Proxy version v1 should proxy through a service and a pod | passed | passed |
| Service endpoints latency should not be very high | passed | passed |
| ServiceCIDR and IPAddress API should support IPAddress API operations | passed | passed |
| ServiceCIDR and IPAddress API should support ServiceCIDR API operations | passed | passed |
| Services should be able to change the type from ClusterIP to ExternalName | passed | passed |
| Services should be able to change the type from ExternalName to ClusterIP | passed | passed |
| Services should be able to change the type from ExternalName to NodePort | passed | passed |
| Services should be able to change the type from NodePort to ExternalName | passed | passed |
| Services should be able to create a functioning NodePort service | passed | passed |
| Services should be able to switch session affinity for NodePort service | passed | passed |
| Services should be able to switch session affinity for service with type clusterIP | passed | passed |
| Services should complete a service status lifecycle | passed | passed |
| Services should delete a collection of services | passed | passed |
| Services should find a service from listing all namespaces | passed | passed |
| Services should have session affinity work for NodePort service | passed | passed |
| Services should have session affinity work for service with type clusterIP | passed | passed |
| Services should provide secure master service | passed | – |
| Services should serve a basic endpoint from pods | passed | passed |
| Services should serve endpoints on same port and different protocols | passed | passed |
| Services should serve multiport endpoints from pods | passed | passed |
| Services should test the lifecycle of an Endpoint | passed | – |

### sig-node

| Test | v1.34.11 | v1.37.0 |
|---|---|---|
| CRUD Tests resource.k8s.io/v1 DeviceClass | – | passed |
| CRUD Tests resource.k8s.io/v1 DeviceTaintRule | – | passed |
| CRUD Tests resource.k8s.io/v1 ResourceClaim | – | passed |
| CRUD Tests resource.k8s.io/v1 ResourceClaimTemplate | – | passed |
| CRUD Tests resource.k8s.io/v1 ResourceSlice | – | passed |
| ConfigMap should be consumable as environment variable names with various prefixes | passed | passed |
| ConfigMap should be consumable via environment variable | passed | passed |
| ConfigMap should be consumable via the environment | passed | passed |
| ConfigMap should fail to create ConfigMap with empty key | passed | passed |
| ConfigMap should run through a ConfigMap lifecycle | passed | passed |
| ConfigMap should update ConfigMap successfully | – | passed |
| Container Lifecycle Hook when create a pod with lifecycle hook should execute poststart exec hook properly | passed | passed |
| Container Lifecycle Hook when create a pod with lifecycle hook should execute poststart http hook properly | passed | passed |
| Container Lifecycle Hook when create a pod with lifecycle hook should execute prestop exec hook properly | passed | passed |
| Container Lifecycle Hook when create a pod with lifecycle hook should execute prestop http hook properly | passed | passed |
| Container Runtime blackbox test on terminated container should report termination message as empty when pod succeeds and TerminationMessagePolicy FallbackToLogsOnError is set | passed | passed |
| Container Runtime blackbox test on terminated container should report termination message from file when pod succeeds and TerminationMessagePolicy FallbackToLogsOnError is set | passed | passed |
| Container Runtime blackbox test on terminated container should report termination message from log output if TerminationMessagePolicy FallbackToLogsOnError is set | passed | passed |
| Container Runtime blackbox test on terminated container should report termination message if TerminationMessagePath is set as non-root user and at a non-default path | passed | passed |
| Container Runtime blackbox test when starting a container that exits should run with the expected status | passed | passed |
| Containers should be able to override the image's default arguments (container cmd) | passed | passed |
| Containers should be able to override the image's default command (container entrypoint) | passed | passed |
| Containers should be able to override the image's default command and arguments | passed | passed |
| Containers should use the image defaults if command and args are blank | passed | passed |
| Downward API should provide container's limits.cpu/memory and requests.cpu/memory as env vars | passed | passed |
| Downward API should provide default limits.cpu/memory from node allocatable | passed | passed |
| Downward API should provide host IP as an env var | passed | passed |
| Downward API should provide hostIPs as an env var | passed | passed |
| Downward API should provide pod UID as env vars | passed | passed |
| Downward API should provide pod name, namespace and IP address as env vars | passed | passed |
| Ephemeral Containers should update the ephemeral containers in an existing pod | failed, excepted | failed, excepted |
| Ephemeral Containers will start an ephemeral container in an existing pod | failed, excepted | failed, excepted |
| ImageVolume should succeed with pod and pull policy of Always | – | passed |
| InitContainer should invoke init containers on a RestartAlways pod | passed | passed |
| InitContainer should invoke init containers on a RestartNever pod | passed | passed |
| InitContainer should not start app containers and fail the pod if init containers fail on a RestartNever pod | passed | passed |
| InitContainer should not start app containers if init containers fail on a RestartAlways pod | passed | passed |
| Kubelet when scheduling a busybox command in a pod should print the output to logs | passed | passed |
| Kubelet when scheduling a busybox command that always fails in a pod should be possible to delete | passed | passed |
| Kubelet when scheduling a busybox command that always fails in a pod should have an terminated reason | passed | passed |
| Kubelet when scheduling a read only busybox container should not write to root filesystem | passed | passed |
| Kubelet when scheduling an agnhost Pod with hostAliases should write entries to /etc/hosts | passed | passed |
| KubeletManagedEtcHosts should test kubelet managed /etc/hosts file | passed | passed |
| Lease lease API should be available | passed | passed |
| NoExecuteTaintManager Multiple Pods evicts pods with minTolerationSeconds | passed | passed |
| NoExecuteTaintManager Single Pod removing taint cancels eviction | passed | passed |
| Node Lifecycle should run through the lifecycle of a node | passed | passed |
| Pod InPlace Resize Container burstable pods - extended 6 containers - various operations performed (including adding limits and requests) | – | passed |
| Pod InPlace Resize Container burstable pods - extended resize with equivalents | – | passed |
| Pod InPlace Resize Container resize pod via the replace endpoint | – | failed, excepted |
| PodTemplates should delete a collection of pod templates | passed | passed |
| PodTemplates should replace a pod template | passed | passed |
| PodTemplates should run the lifecycle of PodTemplates | passed | passed |
| Pods Extended (pod generation) Pod Generation custom-set generation on new pods and graceful delete | – | failed, excepted |
| Pods Extended (pod generation) Pod Generation issue 500 podspec updates and verify generation and observedGeneration eventually converge | – | failed, excepted |
| Pods Extended (pod generation) Pod Generation pod generation should start at 1 and increment per update | – | failed, excepted |
| Pods Extended Pods Set QOS Class should be set on Pods with matching resource requests and limits for memory and cpu | passed | passed |
| Pods should allow activeDeadlineSeconds to be updated | passed | passed |
| Pods should be submitted and removed | passed | passed |
| Pods should be updated | passed | passed |
| Pods should contain environment variables for services | passed | passed |
| Pods should delete a collection of pods | passed | passed |
| Pods should get a host IP | passed | passed |
| Pods should patch a pod status | passed | passed |
| Pods should run through the lifecycle of Pods and PodStatus | passed | passed |
| Pods should support remote command execution over websockets | passed | passed |
| Pods should support retrieving logs from the container over websockets | passed | passed |
| PreStop should call prestop when killing a pod | passed | passed |
| Probing container should \*not\* be restarted with a /healthz http liveness probe | passed | passed |
| Probing container should \*not\* be restarted with a GRPC liveness probe | passed | passed |
| Probing container should \*not\* be restarted with a exec "cat /tmp/health" liveness probe | passed | passed |
| Probing container should \*not\* be restarted with a tcp:8080 liveness probe | passed | passed |
| Probing container should be restarted with a /healthz http liveness probe | passed | passed |
| Probing container should be restarted with a GRPC liveness probe | passed | passed |
| Probing container should be restarted with a exec "cat /tmp/health" liveness probe | passed | passed |
| Probing container should have monotonically increasing restart count | passed | passed |
| Probing container with readiness probe should not be ready before initial delay and never restart | passed | passed |
| Probing container with readiness probe that fails should never be ready and never restart | passed | passed |
| RuntimeClass should reject a Pod requesting a deleted RuntimeClass | passed | passed |
| RuntimeClass should reject a Pod requesting a non-existent RuntimeClass | passed | passed |
| RuntimeClass should schedule a Pod requesting a RuntimeClass and initialize its Overhead | passed | passed |
| RuntimeClass should schedule a Pod requesting a RuntimeClass without PodOverhead | passed | passed |
| RuntimeClass should support RuntimeClasses API operations | passed | passed |
| Secrets should be consumable as environment variable names variable names with various prefixes | passed | passed |
| Secrets should be consumable from pods in env vars | passed | passed |
| Secrets should be consumable via the environment | passed | passed |
| Secrets should fail to create secret due to empty secret key | passed | passed |
| Secrets should patch a secret | passed | passed |
| Security Context When creating a container with runAsUser should run the container with uid 65534 | passed | passed |
| Security Context When creating a pod with privileged should run the container as unprivileged when false | passed | passed |
| Security Context When creating a pod with readOnlyRootFilesystem should run the container with writable rootfs when readOnlyRootFilesystem=false | passed | passed |
| Security Context should support container.SecurityContext.RunAsUser And container.SecurityContext.RunAsGroup | passed | passed |
| Security Context should support pod.Spec.SecurityContext.RunAsUser And pod.Spec.SecurityContext.RunAsGroup | passed | passed |
| Security Context when creating containers with AllowPrivilegeEscalation should not allow privilege escalation when false | passed | passed |
| Sysctls should reject invalid sysctls | passed | passed |
| Sysctls should support sysctls | passed | passed |
| Variable Expansion should allow composing env vars into new env vars | passed | passed |
| Variable Expansion should allow substituting values in a container's args | passed | passed |
| Variable Expansion should allow substituting values in a container's command | passed | passed |
| Variable Expansion should allow substituting values in a volume subpath | passed | passed |
| Variable Expansion should fail substituting values in a volume subpath with absolute path | passed | passed |
| Variable Expansion should fail substituting values in a volume subpath with backticks | passed | passed |
| Variable Expansion should succeed in writing subpaths in container | passed | passed |
| Variable Expansion should verify that a failing subpath expansion can be modified during the lifecycle of a container | passed | passed |

### sig-scheduling

| Test | v1.34.11 | v1.37.0 |
|---|---|---|
| LimitRange should create a LimitRange with defaults and ensure pod has those defaults applied. | passed | passed |
| LimitRange should list, patch and delete a LimitRange by collection | passed | passed |
| SchedulerPredicates validates resource limits of pods that are allowed to run | passed | passed |
| SchedulerPredicates validates that NodeSelector is respected if matching | passed | passed |
| SchedulerPredicates validates that NodeSelector is respected if not matching | passed | passed |
| SchedulerPredicates validates that there exists conflict between pods with same hostPort and protocol but one using 0.0.0.0 hostIP | passed | passed |
| SchedulerPreemption PreemptionExecutionPath runs ReplicaSets to verify preemption running path | passed | passed |
| SchedulerPreemption PriorityClass endpoints verify PriorityClass endpoints can be operated with different HTTP methods | passed | passed |
| SchedulerPreemption validates basic preemption works | passed | passed |
| SchedulerPreemption validates lower priority pod preemption by critical pod | passed | passed |
| SchedulerPreemption validates pod disruption condition is added to the preempted pod | passed | passed |

### sig-storage

| Test | v1.34.11 | v1.37.0 |
|---|---|---|
| CSIInlineVolumes should run through the lifecycle of a CSIDriver | passed | passed |
| CSIInlineVolumes should support CSIVolumeSource in Pod API | passed | passed |
| CSINodes CSI Conformance should run through the lifecycle of a csinode | passed | passed |
| CSIStorageCapacity should support CSIStorageCapacities API operations | passed | passed |
| ConfigMap binary data should be reflected in volume | passed | passed |
| ConfigMap optional updates should be reflected in volume | passed | passed |
| ConfigMap should be consumable from pods in volume | passed | passed |
| ConfigMap should be consumable from pods in volume as non-root | passed | passed |
| ConfigMap should be consumable from pods in volume with defaultMode set | passed | passed |
| ConfigMap should be consumable from pods in volume with mappings | passed | passed |
| ConfigMap should be consumable from pods in volume with mappings and Item mode set | passed | passed |
| ConfigMap should be consumable from pods in volume with mappings as non-root | passed | passed |
| ConfigMap should be consumable in multiple volumes in the same pod | passed | passed |
| ConfigMap should be immutable if `immutable` field is set | passed | passed |
| ConfigMap updates should be reflected in volume | passed | passed |
| Downward API volume should provide container's cpu limit | passed | passed |
| Downward API volume should provide container's cpu request | passed | passed |
| Downward API volume should provide container's memory limit | passed | passed |
| Downward API volume should provide container's memory request | passed | passed |
| Downward API volume should provide node allocatable (cpu) as default cpu limit if the limit is not set | passed | passed |
| Downward API volume should provide node allocatable (memory) as default memory limit if the limit is not set | passed | passed |
| Downward API volume should provide podname only | passed | passed |
| Downward API volume should set DefaultMode on files | passed | passed |
| Downward API volume should set mode on item file | passed | passed |
| Downward API volume should update annotations on modification | passed | passed |
| Downward API volume should update labels on modification | passed | passed |
| EmptyDir volumes pod should support shared volumes between containers | passed | passed |
| EmptyDir volumes should support (non-root,0644,default) | passed | passed |
| EmptyDir volumes should support (non-root,0644,tmpfs) | passed | passed |
| EmptyDir volumes should support (non-root,0666,default) | passed | passed |
| EmptyDir volumes should support (non-root,0666,tmpfs) | passed | passed |
| EmptyDir volumes should support (non-root,0777,default) | passed | passed |
| EmptyDir volumes should support (non-root,0777,tmpfs) | passed | passed |
| EmptyDir volumes should support (root,0644,default) | passed | passed |
| EmptyDir volumes should support (root,0644,tmpfs) | passed | passed |
| EmptyDir volumes should support (root,0666,default) | passed | passed |
| EmptyDir volumes should support (root,0666,tmpfs) | passed | passed |
| EmptyDir volumes should support (root,0777,default) | passed | passed |
| EmptyDir volumes should support (root,0777,tmpfs) | passed | passed |
| EmptyDir volumes volume on default medium should have the correct mode | passed | passed |
| EmptyDir volumes volume on tmpfs should have the correct mode | passed | passed |
| EmptyDir wrapper volumes should not cause race condition when used for configmaps | passed | passed |
| EmptyDir wrapper volumes should not conflict | passed | passed |
| PersistentVolumes CSI Conformance should apply changes to a pv/pvc status | passed | passed |
| PersistentVolumes CSI Conformance should run through the lifecycle of a PV and a PVC | passed | passed |
| Projected combined should project all components that make up the projection API | passed | passed |
| Projected configMap optional updates should be reflected in volume | passed | passed |
| Projected configMap should be consumable from pods in volume | passed | passed |
| Projected configMap should be consumable from pods in volume as non-root | passed | passed |
| Projected configMap should be consumable from pods in volume with defaultMode set | passed | passed |
| Projected configMap should be consumable from pods in volume with mappings | passed | passed |
| Projected configMap should be consumable from pods in volume with mappings and Item mode set | passed | passed |
| Projected configMap should be consumable from pods in volume with mappings as non-root | passed | passed |
| Projected configMap should be consumable in multiple volumes in the same pod | passed | passed |
| Projected configMap updates should be reflected in volume | passed | passed |
| Projected downwardAPI should provide container's cpu limit | passed | passed |
| Projected downwardAPI should provide container's cpu request | passed | passed |
| Projected downwardAPI should provide container's memory limit | passed | passed |
| Projected downwardAPI should provide container's memory request | passed | passed |
| Projected downwardAPI should provide node allocatable (cpu) as default cpu limit if the limit is not set | passed | passed |
| Projected downwardAPI should provide node allocatable (memory) as default memory limit if the limit is not set | passed | passed |
| Projected downwardAPI should provide podname only | passed | passed |
| Projected downwardAPI should set DefaultMode on files | passed | passed |
| Projected downwardAPI should set mode on item file | passed | passed |
| Projected downwardAPI should update annotations on modification | passed | passed |
| Projected downwardAPI should update labels on modification | passed | passed |
| Projected secret optional updates should be reflected in volume | passed | passed |
| Projected secret should be consumable from pods in volume | passed | passed |
| Projected secret should be consumable from pods in volume as non-root with defaultMode and fsGroup set | passed | passed |
| Projected secret should be consumable from pods in volume with defaultMode set | passed | passed |
| Projected secret should be consumable from pods in volume with mappings | passed | passed |
| Projected secret should be consumable from pods in volume with mappings and Item Mode set | passed | passed |
| Projected secret should be consumable in multiple volumes in a pod | passed | passed |
| Secrets optional updates should be reflected in volume | passed | passed |
| Secrets should be able to mount in a volume regardless of a different secret existing with same name in different namespace | passed | passed |
| Secrets should be consumable from pods in volume | passed | passed |
| Secrets should be consumable from pods in volume as non-root with defaultMode and fsGroup set | passed | passed |
| Secrets should be consumable from pods in volume with defaultMode set | passed | passed |
| Secrets should be consumable from pods in volume with mappings | passed | passed |
| Secrets should be consumable from pods in volume with mappings and Item Mode set | passed | passed |
| Secrets should be consumable in multiple volumes in a pod | passed | passed |
| Secrets should be immutable if `immutable` field is set | passed | passed |
| StorageClasses CSI Conformance should run through the lifecycle of a StorageClass | passed | passed |
| Subpath Atomic writer volumes should support subpaths with configmap pod | passed | passed |
| Subpath Atomic writer volumes should support subpaths with configmap pod with mountPath of existing file | passed | passed |
| Subpath Atomic writer volumes should support subpaths with downward pod | passed | passed |
| Subpath Atomic writer volumes should support subpaths with projected pod | passed | passed |
| Subpath Atomic writer volumes should support subpaths with secret pod | passed | passed |
| VolumeAttachment Conformance should apply changes to a volumeattachment status | passed | passed |
| VolumeAttachment Conformance should run through the lifecycle of a VolumeAttachment | passed | passed |
| VolumeAttributesClass should run through the lifecycle of a VolumeAttributesClass | – | passed |
