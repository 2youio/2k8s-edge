# A step of your own on the hosts of edge nodes

An `EdgeNodeUpgrade` can run a pod of yours on each node in its turn, before the node gets the target versions: to
update a firewall, kernel parameters, or whatever else you keep on these hosts. If it fails, the node keeps its versions
and its group stops.

1. Install `2k8s-edge-host-step.yaml`. It makes the namespace `2k8s-edge-host`, and lets `2k8s-hub` run your pod there and
   no other. If you have `2k8s-edge-kubeedge.yaml`, it must be of the same release.
2. Apply your PodTemplate `host-step` and what it mounts there, as in [example.yaml](example.yaml). Its label
   `edge.2you.io/host-step` is the revision of the step, such as a hash of your scripts.
3. Name the revision in the upgrade:

   ```yaml
   spec:
     build: "2027.02"
     versions: {kubelet: v1.34.2, kubeApi: 0.9.0} # may be those that the nodes have
     hostStep:
       revision: "1"
       withoutDrain: true # nodes that have these versions already are not drained
   ```

**Who may write PodTemplates, ConfigMaps or Secrets in `2k8s-edge-host` is root on every edge node; who may create pods, in
whichever way, on every node.** That is anyone with the ClusterRole `edit` for all namespaces too. Who may only create
`EdgeNodeUpgrade`s can run the step that is there, and no other.

Someone who takes over `2k8s-hub` cannot change what the step does, but can run it at any time, and on any node: the label
in the `nodeSelector` keeps mistakes off the core, not them.

A node gets the step once for each revision, also if its versions stay the same, and a node that has just joined gets it
in the next upgrade. A node that is offline, or not Ready though it has the versions, is pending and gets it when it is
back. If the PodTemplate gets another revision meanwhile, the nodes left are pending too, until the next upgrade.

## The PodTemplate

- It must have `restartPolicy: Never`, `automountServiceAccountToken: false`, and the `nodeSelector` of the example.
- It must not have `nodeName`, `tolerations`, `priorityClassName` and `activeDeadlineSeconds`: `2k8s-hub` sets them. Nor
  `priority`, `preemptionPolicy` and `schedulingGates`.
- Of its own labels and annotations the pod gets none. It gets these annotations, for the downward API:

  | Annotation | |
  |---|---|
  | `edge.2you.io/build` | `spec.build` |
  | `edge.2you.io/host-step` | the revision |
  | `edge.2you.io/kubelet-version`, `edge.2you.io/kube-api-version` | the target versions, which the node gets after the step |
  | `edge.2you.io/deadline` | when `2k8s-hub` gives up, in seconds since 1970 |

- A webhook that changes the images or other fields of Jobs, but not of PodTemplates, makes the apiserver refuse the Job.
- Give each revision ConfigMaps of its own, `immutable` and with another name: `2k8s-hub` cannot see that the content
  of one has changed. Keep secrets out of them: whoever takes an edge node over can read what the step mounts.

## What the step must keep to

- Exit code 0 is success. Else the reason in the upgrade's status is the termination message, or with
  `terminationMessagePolicy: FallbackToLogsOnError` the last lines of the log.
- It can run again at any time, after a success too, and be cut off half way, by a reboot or at the deadline.
- Two can run at once, if one goes on while its node is offline: take a lock on the host.
- It must take the annotations as data, and never run them as code.
- The host must work with the old and the new versions after it. `2k8s-edge` does not undo a step.
- What must not end with the pod has to run as a unit of the host's systemd.
