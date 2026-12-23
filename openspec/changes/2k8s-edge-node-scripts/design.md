# Design

The outline of the scripts, their names, options and exit codes, comes before they are built. This is what is settled.

## Who does what

| | Upgrade of a 2k8s-edge node | Conversion from KubeEdge, or back |
|---|---|---|
| Runs | anywhere with kubectl | on the host, as root |
| Gets to the node | the Node's annotation, through the tunnel | the caller brings it there: before the conversion the node has no agent of ours |
| One node | cordon, drain if asked to, host step, target, wait, uncordon | checks, downloads, a try of the hub, the switch, a wait for the kubelet |
| The caller | which nodes, in which order, stop at a failure, the report | the same, and cordon, drain, the bootstrap token, a new podCIDR, labels |
| If it fails | the agent goes back to the versions of before | the host runs edgecore again |

**Why not one script for both:** the way to the node differs. A KubeEdge node has nothing that takes a target from the cluster; the Job
did that, at the price of a privileged pod, an image, and rights in the hub to make both.

## What a script must be

- **Safe to interrupt anywhere, and to run again.** It marks its own cordon, as `2you.io/upgrade-cordon` does today, and never lifts another's.
- **For one node**, so that a caller can stop between two. It never picks nodes.
- **With the caller's rights**, not the hub's: who may drain a node may upgrade it.
- **Told apart by exit code**: done, failed with a reason on the last line, not reachable. A pipeline must not read logs for that.
- **POSIX sh** with kubectl, from the release's `2k8s-edge-deploy` archive.

A node that is offline can be given its target without waiting: the agent applies it when the node is back [v: it reads the Node at each
connection]. Nobody drains it then; an ordinary upgrade needs no drain, as containers run on.

## A new podCIDR

Nobody can change the podCIDR of a Node, and one that kube-controller-manager gave may not be of a range that `2k8s-hub` gives. Then the caller deletes the Node
once it is drained, waits until `cloudcore` has forgotten it, and creates it again with all else it had. Between the two the caller holds the only copy,
so it must be in a file before the Node goes. [?] A small script of its own for this, or a description.

## Rejected

- **Both, the CRD and scripts**: two ways to one end, and the hub keeps the rights.
- **A CRD of its own for conversions**: they are done once for each node, by people who have a rolling upgrade.
- **A script that goes over all nodes**: the caller does that already, and stops, reports and resumes in its own way.
