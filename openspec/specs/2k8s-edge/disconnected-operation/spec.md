# 2k8s-edge/disconnected-operation Specification

## Purpose

What an edge node does, and does not do, without the core, and what ends its time offline.

## Why a 404 is repeated: Calico

When calico-node starts, it asks for things that most clusters do not have. Online the apiserver's `404` tells it to go on
without them. After a reboot during an outage nothing on the node has them either, and a `503`, the answer for anything that is
not in the cache, stops it. Checked against the source of Calico v3.33:

| calico-node asks for | Who has it | What for | With `503` |
|---|---|---|---|
| ConfigMap `kube-system/kubeadm-config` | clusters made with kubeadm | the range of its default IP pool (`podSubnet`), and the type of the cluster | it exits, and pods on the pod network get no address |
| ConfigMap `kube-system/full-cluster-state` | clusters made by Rancher | the type of the cluster | the same |
| the list of `virtualmachineinstancemigrations` of `kubevirt.io` | clusters with KubeVirt | live migration of virtual machines | Felix waits for it, and calico-node does not get ready |

- **Nearly every cluster is affected,** as it lacks at least one of the two ConfigMaps.
- **Why not `404` for all that is not in the cache:** the object may exist, and the node may only never have asked for it. calico-node
  would then go on as if it did not. So only what the apiserver itself has said is repeated, and only to the identity it said it to.
- **What it needs:** calico-node has started once through the node's `2k8s-kube-api` while the node was connected.
- **It is not enough alone:** calico-node also creates objects, as follows, and writes annotations, see `2k8s-edge/offline-writes`.

## Why a create is answered with 409: Calico

calico-node makes sure of its defaults whenever it starts. For most it asks first, and the cache answers. Its Tiers it creates
without asking, and relies on the apiserver's `409 AlreadyExists`. Checked against the source of Calico v3.33:

| calico-node creates | When | Offline it gets | With `503` |
|---|---|---|---|
| the Tiers `default`, `kube-admin` and `kube-baseline` | whenever it starts, without a get before | `409`, and goes on | it exits, and pods on the pod network get no address |
| ClusterInformation, IPPools, and the default FelixConfiguration, BGPConfiguration and IPAMConfiguration | only if a get says that there is none | no create: the get is answered from the cache | |

- **Why that is safe:** `409` changes nothing, and the client gets it only for an object that a get of its own would show it. If the
  object has been deleted on the core during the outage, the client learns that after the reconnect, as with all that the cache answers.
- **Why not `409` for every create:** the object may not exist, and the client would believe that it does. It gets `503`.
- **An object that calico-node created itself,** such as the IPAMConfiguration at its first start in a cluster, is kept from the
  answer to the create. Else the `404` to the get before would be repeated, and calico-node would create it again, and exit.
- **What it needs:** calico-node has read the Tiers through the node's `2k8s-kube-api` while the node was connected. Felix does,
  where it does not use Typha.

## Requirements

### Requirement: Running workloads survive the loss of the core
While an edge node's tunnel is down, its running pods SHALL keep running and serving, and its
containers that exit SHALL be restarted in the same sandbox, unless their image must be pulled. 2k8s-edge SHALL set no limit to this
time: the core SHALL NOT evict the pods unless a limit is set for the node.

#### Scenario: Long partition
- **WHEN** an edge node's tunnel is down for 30 days
- **THEN** every pod that ran before still runs, with no restart caused by the outage, and after reconnect no pod of the node is deleted by the core

#### Scenario: Limit set and passed
- **WHEN** the node's `Site` had `autonomySeconds: 3600` before its pods were bound, and the tunnel stays down for longer
- **THEN** the core evicts the pods that do not tolerate it, as for any unreachable node

### Requirement: Pods bound to edge nodes tolerate the outage
2k8s-hub SHALL add `NoExecute` tolerations of `node.kubernetes.io/unreachable` and
`node.kubernetes.io/not-ready` to every pod bound to an edge node, unless the pod carries
`edge.2you.io/autonomy: "false"` as a label or an annotation. They SHALL have no `tolerationSeconds`, or the node's autonomy when
its label `edge.2you.io/autonomy-seconds` or its `Site` gives one. A pod that tolerates the outage for
longer already SHALL NOT be changed.

#### Scenario: Deployment pod on an edge node
- **WHEN** a Deployment pod is bound to an edge node with no limit set
- **THEN** within 10 s it tolerates `unreachable` and `not-ready` without `tolerationSeconds`

#### Scenario: Node with a limit
- **WHEN** a pod is bound to a node labelled `edge.2you.io/autonomy-seconds=3600`
- **THEN** it tolerates both for 3600 s

#### Scenario: Pod opts out
- **WHEN** the pod carries `edge.2you.io/autonomy: "false"`
- **THEN** its tolerations are not changed

### Requirement: Nothing of 2k8s-edge expires offline
`2k8s-kube-api` SHALL NOT drop cached objects, discovery documents or stored tokens by their age while
the tunnel is down. Its own serving certificate SHALL be renewed early enough to be valid for at least
11 months after any loss of the connection.

#### Scenario: Object not read for long
- **WHEN** the tunnel has been down for 60 days and a client asks for a ConfigMap it last read before that
- **THEN** it gets the cached ConfigMap

### Requirement: The end of a node's time offline is visible
`2k8s-kube-api` SHALL export when the kubelet's client certificate expires, as a metric and in the
verbose health answer. A node whose certificate has expired SHALL be able to come back with a new
bootstrap token, keeping its name and its running pods.

#### Scenario: Certificate expired
- **WHEN** a node comes back after its kubelet's certificate has expired, and gets a new bootstrap token
- **THEN** it reconnects under the same Node, and its pods were not restarted for it

### Requirement: Pods keep API reads
While the tunnel is down, every client on the node SHALL get cached reads with a token that is
valid by its signature against the cached JWKS, its issuer, audience and expiry, also a token
first seen offline. A token whose `exp` has passed SHALL get `401`.

#### Scenario: Rotated token offline
- **WHEN** the kubelet hands a pod a new token while the tunnel is down, and the pod lists Services with it
- **THEN** it gets the cached list for its ServiceAccount

#### Scenario: Expired token
- **WHEN** a client sends a token past its `exp`
- **THEN** it gets `401`

### Requirement: Offline a client is told again that an object does not exist
When the apiserver has answered a client's get with a `404` that names the object, `2k8s-kube-api` SHALL
answer the client's identity the same while the tunnel is down, also after a restart of its own, but not once a
get, list or watch of that identity has shown the object or a write of it may have created it. The same holds for the apiserver's `404` to a list, which says that it does not
serve the API. It SHALL keep the 100 such answers per identity used last,
and that of the last 500 objects the identity has deleted while a stored list of its own still has them.
An object that a client has written, and that a stored list which it does not watch lacks, SHALL be there for its gets: the
last 500 per identity that it has not asked for.

#### Scenario: calico-node after a reboot during an outage
- **WHEN** calico-node, which reads the ConfigMaps `kubeadm-config` and `full-cluster-state` whenever it starts, has got `404` for one or both online, and its node reboots during an outage
- **THEN** it gets `404` again and starts, and pods on the pod network get their addresses

#### Scenario: The object is created later
- **WHEN** the object is created after the `404`, the client gets it, or it comes in one of the client's lists or watches, and then the tunnel goes down
- **THEN** a get does not answer `404`

#### Scenario: The object is still in a stored list
- **WHEN** a client has listed objects without watching them, then gets `404` for one of them, or deletes it, and the tunnel goes down
- **THEN** a get of that object is answered with `404`, or with the object if the delete has only begun, as with finalizers; a list may still have it

#### Scenario: Asked for long ago
- **WHEN** a client that got an object or a `404` runs on for longer than unused entries are kept, and its node then reboots during an outage
- **THEN** it gets the same again: `2k8s-kube-api` has asked the apiserver meanwhile

#### Scenario: The client creates it
- **WHEN** the client creates or updates the object after the `404`, or after a list without it that it does not watch, and starts again while the tunnel is down
- **THEN** its get is answered with the object, unless the answer to the write broke off or had only a part of the object

#### Scenario: No such path
- **WHEN** the `404` to a get was about the path, as for an API that the cluster does not serve
- **THEN** the client gets `503` while the tunnel is down

#### Scenario: List of an API that the cluster does not serve
- **WHEN** the apiserver itself has answered a client's list with `404`, as Felix's of KubeVirt's migrations, and the client sends the list again while the tunnel is down
- **THEN** it gets `404` again, or `503` if it has been shown, or has written, anything of that API

#### Scenario: Another identity
- **WHEN** a client that never asked for the object gets it while the tunnel is down
- **THEN** it gets `503`

### Requirement: A node restarts without the core
`2k8s-kube-api` SHALL start and serve from its disk cache with no tunnel. The kubelet SHALL then start every pod of the node
whose image containerd holds and need not be pulled, and with a CNI that needs no call to the API, or with Calico as below, also those of the pod network. The CNI config of
`2k8s-edge-daemonsets.yaml` SHALL be such a one, with addresses from the node's `spec.podCIDR`.

#### Scenario: Reboot during an outage
- **WHEN** an edge node reboots during an outage
- **THEN** within 5 minutes `2k8s-kube-api`, the kubelet and every pod that ran before are running again with their tokens mounted, pod-network pods with addresses in the node's podCIDR

#### Scenario: Pod-network pod restarted offline
- **WHEN** a Deployment pod on the pod network is given a new sandbox while the tunnel is down
- **THEN** it gets an address from the node's podCIDR with no API write, and serves

#### Scenario: Image not on the node
- **WHEN** a pod restarted offline has `imagePullPolicy: Always`, or an image containerd does not hold
- **THEN** it waits in `ImagePullBackOff` until the registry can be reached

### Requirement: Services follow pods that restart offline
When a patch of a pod's status by the node's kubelet does not reach the apiserver, `2k8s-kube-api` SHALL
show the node's other clients the pod with that status, and in EndpointSlices and Endpoints the pod's
addresses and readiness from it, in lists, gets and watches, in JSON and protobuf, until the apiserver has
the status. It SHALL keep this over a restart of its own. The kubelet SHALL see the pod as the apiserver has
it.

#### Scenario: Reboot during an outage, seen by a Service
- **WHEN** a node restarts offline and a pod behind a Service gets another address
- **THEN** kube-proxy's watch gets the EndpointSlice with the new address, and the Service answers on that node

#### Scenario: 2k8s-kube-api restarts too
- **WHEN** `2k8s-kube-api` restarts after the kubelet has reported the address
- **THEN** lists have the new address, and a watch resumed from before the report gets the object with it

#### Scenario: Pod that is no longer ready
- **WHEN** a pod stops being ready offline, and its Service is known and does not publish addresses that are not ready
- **THEN** its endpoint is shown not ready

#### Scenario: The kubelet sends it again
- **WHEN** the kubelet reads the pod after its patch was refused
- **THEN** it gets the pod without the reported status, and sends the patch again

#### Scenario: Reconnect
- **WHEN** the tunnel is back and the apiserver has accepted the patch, but the EndpointSlice still has the old address
- **THEN** clients go on seeing the new address for up to 30 s, and the apiserver's EndpointSlice as soon as it has it

#### Scenario: The answer was lost
- **WHEN** the apiserver applied the patch but its answer did not arrive
- **THEN** the report ends once the kubelet's watch of its pods shows the same status

#### Scenario: Refused after the reconnect
- **WHEN** the apiserver refuses the patch for good, with `404`, `409` or `422`
- **THEN** clients see the pod and its endpoints as the apiserver has them

#### Scenario: Somebody else reports
- **WHEN** a client other than the node's kubelet sends such a patch offline, or the kubelet sends one for another node's pod or with the UID of another pod
- **THEN** it gets `503`, and nothing that clients see changes

#### Scenario: Another node of the site
- **WHEN** both nodes of a site are offline and a pod on one gets another address
- **THEN** the other node goes on showing the old one until it hears from the core

### Requirement: The kubelet gets the last issued token offline
Offline, `2k8s-kube-api` SHALL answer a kubelet TokenRequest with the last token issued for the
same pod UID, ServiceAccount and audience while the token's own `exp` claim is more than 1 hour
away. It SHALL NOT decide by `status.expirationTimestamp`, which for a default token says 1 hour
although the token is valid for longer. The expiry that it reports to the kubelet SHALL be no later than what the kubelet
asked for, so that the kubelet asks again soon after a reconnect.

#### Scenario: Default token after a reboot
- **WHEN** a node reboots during an outage and runs a pod with the default token volume (`expirationSeconds: 3607`), whose token's `exp` is still more than 1 hour away
- **THEN** the pod starts with that token mounted, and its cached reads are answered

#### Scenario: Token about to expire
- **WHEN** the last issued token's `exp` is less than 1 hour away
- **THEN** the TokenRequest gets `503`, and the pod waits for the tunnel

### Requirement: Writes are refused, not queued
While the tunnel is down, `2k8s-kube-api` SHALL answer a write with `503` and `Retry-After`,
and SHALL NOT replay it later. Only the kubelet's TokenRequest can get an answer, as above, the creation of an object that exists, as below, and what
`2k8s-edge/offline-writes` names. Only the writes that `2k8s-edge/local-writes` keeps SHALL be delivered later. The refusal of the kubelet's patch of a pod's status SHALL have no
`Retry-After`.

#### Scenario: Status after reconnect
- **WHEN** the tunnel comes back after an outage
- **THEN** the node and its pods' status in the cluster are current within 1 minute, from the kubelet's own retries

### Requirement: Offline an object that the client knows exists already
While the tunnel is down, `2k8s-kube-api` SHALL answer the creation of an object with `409 AlreadyExists` if a get
by the same identity would be answered with that object, and as any other write if not. The kubelet SHALL get
`503` for either.

#### Scenario: calico-node's Tiers
- **WHEN** calico-node, which creates its default Tiers whenever it starts and exits if it gets `503`, starts while the tunnel is down
- **THEN** it hears that they exist, and starts, if it has read them before, as Felix does where it does not use Typha

#### Scenario: Deleted by the client
- **WHEN** a client creates an object, deletes it, and creates it again while the tunnel is down, and none of its stored lists has the object
- **THEN** it gets `503`

#### Scenario: Node deleted during the outage
- **WHEN** a node reboots during an outage in which its Node is deleted, and the tunnel comes back
- **THEN** its kubelet registers it again
