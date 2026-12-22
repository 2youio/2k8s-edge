# Design

## The contract of the template

| | |
|---|---|
| Object | `v1` PodTemplate `2k8s-edge-host/host-step`, label `edge.2you.io/host-step: <revision>` (a label value, up to 63 characters) |
| Used as it is | the whole pod spec: containers, init containers, volumes, ServiceAccount, `hostPID`, `hostNetwork`, security context, pull secrets |
| Must have | `restartPolicy: Never`; `nodeSelector` with `capability.2you.io/edge-agent: 2k8s-edge`; `automountServiceAccountToken: false` |
| Must not have | `nodeName`, `activeDeadlineSeconds`, `tolerations`, `priorityClassName`: the hub sets them |
| The hub sets | `nodeName`; toleration of every taint; `activeDeadlineSeconds`, which the kubelet also keeps to offline [v, kubelet's active_deadline.go]; `system-node-critical` |
| The Job | one pod, `backoffLimit: 0`, deleted an hour after its end, owned by the `EdgeNodeUpgrade` |

The step learns about its run from annotations of its pod, through the downward API. So the hub changes nothing in the
containers, and the policy can compare them as a whole:

| Annotation | Value |
|---|---|
| `edge.2you.io/build` | `spec.build` |
| `edge.2you.io/host-step` | the revision |
| `edge.2you.io/kubelet-version`, `edge.2you.io/kube-api-version` | the target versions, set on the node after the step |
| `edge.2you.io/deadline` | when the hub gives up, in seconds since 1970 |

The node's name is `spec.nodeName`. Everything else, such as scripts and address ranges, comes from ConfigMaps of the
namespace that the template mounts. Values that only one node has must be on that node.

**How it ends**: exit code 0 is success. Otherwise the reason is the termination message if the step wrote one, else the
last three lines of the log: that needs `terminationMessagePolicy: FallbackToLogsOnError` in the template.

**What the step must keep to**: it can run again at any time, after a success too, and it can be cut off half way. It must
leave the host working with the old and the new versions, as the versions can be rolled back after it. What must not end
with the pod runs as a unit of the host's systemd, as a conversion does.

## Order on a node

1. Cordon and drain, and with `evictApplications` the DaemonSets, as today.
2. The step, unless the node has the revision. It has `nodeTimeout`, and so have the versions after it.
3. The node's revision label, in the same write as the next phase. It stays if the versions fail then: the next try goes on with them.
4. The target versions, unless the node runs them. Then the end as today.

- **A node that is not Ready but has a tunnel** gets its versions without a drain today, which repairs it. No pod can start
  there, so its step comes after, when it is Ready, with a drain of its own. If it has the target versions already, it is
  pending.
- **An offline node** is pending. If it goes offline during the step, the pod goes on; the hub waits until `nodeTimeout`,
  then fails the node. The next upgrade runs the step again, whatever became of the first.
- **A reboot during the step** ends the pod. The node fails; the next upgrade runs the step again.
- **`spec.stop`** starts no step; one that runs ends as usual.
- **Without a drain**: with `hostStep.withoutDrain`, a node that runs the target versions already is neither cordoned nor
  drained for its step; its turn, the timeout and the stop of the group are as for others. A firewall change needs no drain,
  and one would restart the applications of the whole fleet. A node whose versions change is drained as always. Off by
  default, as only the owner knows what the step restarts. Not together with `evictApplications`.

## When a node is done

Today a node is done when it reports the target versions; the build label is only put on. New: *and* its label
`edge.2you.io.node-restriction.kubernetes.io/host-step` is the revision, if the upgrade has a step. The hub sets it, and
NodeRestriction keeps the kubelet from setting it, so a node cannot claim that its step has run. A node that has just joined
lacks the label and gets the step once, also if its host is current: that must do no harm.

An upgrade without `hostStep` leaves the label alone. The build alone would not do: it would run the step on every node for
each build, also when no host part has changed.

**A template that changes during an upgrade**: before each Job the hub compares the template's revision with the upgrade's.
If they differ, the nodes that have not started are pending, and the message of `Complete` says why. A node that has been
drained by then waits until `nodeTimeout`. Before the first node, such an upgrade is refused as `Invalid`. A pending node of an old upgrade so never
gets the step of a new build. The new upgrade takes it over, as today. The owner must change the revision with the content:
the hub cannot see into the ConfigMaps. Immutable ConfigMaps, named after the revision, make a mistake there impossible.

## Security

The step is root on every edge node. Who can do what:

| Who | Can | Kept by |
|---|---|---|
| may write PodTemplates or ConfigMaps in `2k8s-edge-host` | run anything on every edge node, as with a privileged DaemonSet | the cluster's RBAC: only its administrators |
| may create `EdgeNodeUpgrade`s | run the step of the current template on edge nodes, no other | the revision selects nothing: there is one template |
| the hub | make Jobs from the template, on nodes it names | the policy below |
| an edge node | read what the step mounts on it; not skip its step | so nothing secret of other nodes goes into the template |

**Why one fixed name, and not the name of a template in the upgrade.** The admission policy gets the template as its
parameter. A binding names its parameter, or takes all that match a selector and evaluates the policy for each of them.
With several, a policy that skips those the Job does not name also lets a Job pass that names one that does not exist.
With one, the Job must equal it, and a missing one denies [v, `parameterNotFoundAction: Deny`, as for conversions].

**The policy**, for each Job that the hub creates in `2k8s-edge-host`:
- each field of the pod spec equals the template's, but for the four that the hub sets, with their fixed values;
- `nodeName` is set, one pod runs, and the annotations are all of those above, of a plain character set;
- the pod's revision is the template's;
- of the Job's other fields only those are there that the hub sets or the apiserver fills in: `podFailurePolicy`, for
  one, could run the step again and again.

A second policy lets the hub write nothing else in this namespace: it may patch pods, and so their annotations, and an
owner may let it create ConfigMaps for its CAs.

Checked with the apiserver's own evaluator (v0.37.4) in a throwaway test [v]: a Job with another image, environment,
volume, security context or `hostPID`, or with one container more or less, is refused; the same pod passes. The specs are
compared as maps, so that no field is left out, not even one of a later Kubernetes. A test changes each field of `PodSpec`.

The conversion's policy covers Jobs in `2k8s-edge`; it and the new one are split by namespace in `matchConstraints`. The
apiserver looks for a policy's parameter before its `matchConditions` [v, its dispatcher], so without that each would refuse
everyone's Jobs in the whole cluster while its parameter is missing. Now a Job of the hub in any
other namespace stays without a right. The hub gets in `2k8s-edge-host`: `create` and `get` on Jobs, `get` on this one
PodTemplate; no right on ConfigMaps or Secrets. In its own namespace it may create ConfigMaps for its CAs, and so could
supply one that a template lacks; that is why the step has a namespace of its own.

**What is left**: a taken-over hub can run the owner's step at any time and on any node with the label of edge nodes, and it
can set that label, also on the control plane. It cannot change what the step does. The step must take the annotations as data, never as code.

## Rejected

- **A DaemonSet with its own rollout**: no order of groups, no stop.
- **The node agent runs the step**: the agent would run whatever the cluster holds, for each owner's needs. A Job has an image,
  logs, a time limit and an admission policy.
- **A Job template inside the `EdgeNodeUpgrade`**: whoever may create an upgrade would be root on every edge node.
- **The template in a ConfigMap**: no validation or defaults by the apiserver, and the policy could not compare it.

## Decided with the first user

- `withoutDrain` is needed; off by default is right.
- No step in mode `Convert`: the owner starts an upgrade with the step after it.
- When the template has another revision, the nodes left wait with the reason, and the next upgrade takes them over.
- The step does not run at a boot. What it does must last over a reboot by itself.
- A host on which the step cannot work fails, and stops its group: the step must say why in its last lines.
