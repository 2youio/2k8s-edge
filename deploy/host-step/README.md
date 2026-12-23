# A step of your own on the hosts of edge nodes

[`upgrade-node.sh`](../../docs/releases.md#upgrading-a-node) can run a pod of yours on the node before the node gets the target versions: to
update a firewall, kernel parameters, or whatever else you keep on these hosts. If it fails, the node keeps its versions,
and the script ends with 3.

1. Apply a PodTemplate `host-step` in the namespace `2k8s-edge-host`, and what it mounts there, as in [example.yaml](example.yaml). Its label
   `edge.2you.io/host-step` is the revision of the step, such as a hash of your scripts.
2. Name the revision. The versions may be those that the node has:

   ```sh
   upgrade-node.sh --node edge-0001 --build 2027.02 --kubelet v1.34.2 --kube-api 26.12.0 --host-step 1
   ```

**Who may write PodTemplates, ConfigMaps or Secrets in `2k8s-edge-host` is root on every edge node; who may create pods, in
whichever way, on every node.** That is anyone with the ClusterRole `edit` for all namespaces, and whoever runs the script with a host step.

A node gets the step once for each revision, also if its versions stay the same: the label
`edge.2you.io.node-restriction.kubernetes.io/host-step` has the last one that has succeeded, and no node can write it. If a node has not had the
revision asked for, and the PodTemplate is of another one, the script refuses.

## The PodTemplate

- It must have `restartPolicy: Never`, `automountServiceAccountToken: false`, and the `nodeSelector` of the example.
- It must not have `nodeName`, `tolerations`, `priorityClassName` and `activeDeadlineSeconds`: the script sets them. Nor
  `priority`, `preemptionPolicy` and `schedulingGates`.
- Of its own labels and annotations the pod gets none. It gets these annotations, for the downward API:

  | Annotation | |
  |---|---|
  | `edge.2you.io/build` | that of `--build` |
  | `edge.2you.io/host-step` | the revision |
  | `edge.2you.io/kubelet-version`, `edge.2you.io/kube-api-version` | the target versions, which the node gets after the step |
  | `edge.2you.io/deadline` | when the Job is ended, in seconds since 1970 |

- A webhook that changes the images or other fields of Jobs, but not of PodTemplates, makes the apiserver refuse the Job.
- Give each revision ConfigMaps of its own, `immutable` and with another name: the script cannot see that the content
  of one has changed. Keep secrets out of them: whoever takes an edge node over can read what the step mounts.

## What the step must keep to

- Exit code 0 is success. Else the script's `reason` is the termination message, or with
  `terminationMessagePolicy: FallbackToLogsOnError` the last lines of the log.
- With versions that the node has already, the pods keep running during the step, also with `--drain`: if it restarts containers, drain the node yourself.
- It can run again at any time, after a success too, and be cut off half way, by a reboot or at the deadline.
- Two can run at once, if one goes on while its node is offline: take a lock on the host.
- It must take the annotations as data, and never run them as code.
- The host must work with the old and the new versions after it. `2k8s-edge` does not undo a step.
- What must not end with the pod has to run as a unit of the host's systemd.
