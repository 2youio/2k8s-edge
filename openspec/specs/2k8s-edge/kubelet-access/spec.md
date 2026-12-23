# 2k8s-edge/kubelet-access Specification

## Purpose

How the core reaches the kubelets of edge nodes, for `exec`, `logs`, `attach`, `port-forward` and metrics.

## Requirements

### Requirement: exec, logs, attach and port-forward reach 2k8s-edge pods
`kubectl exec`, `logs` (with `--follow`), `attach` and `port-forward` on a pod of a 2k8s-edge
node SHALL work through the kube-apiserver, over the node's tunnel, with no inbound connection
to the node. Streams SHALL stay open as long as the client keeps them, across 2k8s-hub peer
forwarding.

#### Scenario: exec
- **WHEN** an operator runs `kubectl exec -it <pod> -- sh` on a pod of a 2k8s-edge node behind NAT
- **THEN** an interactive shell opens, and input and output pass both ways

#### Scenario: logs follow
- **WHEN** an operator runs `kubectl logs -f <pod>` for 30 minutes
- **THEN** new lines arrive within 2 s of being written, for the whole 30 minutes

#### Scenario: port-forward
- **WHEN** an operator runs `kubectl port-forward <pod> 8080:80` and sends 100 MiB through it
- **THEN** the bytes arrive intact, and two parallel connections through the same forward both work

#### Scenario: Tunnel down
- **WHEN** the node's tunnel is down
- **THEN** exec, logs and port-forward fail at once, not after a timeout of minutes, and the hub counts them with the result `no_tunnel`

### Requirement: TLS between the apiserver and the kubelet is end to end
The kubelet's serving TLS SHALL terminate at the kube-apiserver; 2k8s-hub and `2k8s-kube-api`
SHALL only copy bytes. The kubelet SHALL authenticate and authorize the apiserver's client
certificate as it does on a core node.

#### Scenario: Anonymous kubelet access
- **WHEN** a stream reaches the kubelet without the apiserver's client certificate
- **THEN** the kubelet refuses it with 401

### Requirement: One port leads to the local 2k8s-hub
All 2k8s-edge kubelets SHALL listen on one port, a setting that is not 10250, and their Nodes SHALL keep their real
`InternalIP`. What a control plane host's own processes dial at that port SHALL go to the 2k8s-hub on the same host, which
SHALL send it into the tunnel of the edge node whose first `InternalIP` was dialled. No flag of the apiserver SHALL be needed.

#### Scenario: Webhook
- **WHEN** the apiserver calls an admission webhook whose Service has the shared port and runs on a core node, with kube-proxy in its iptables mode
- **THEN** kube-proxy's rule applies first, and the call does not go through 2k8s-hub

#### Scenario: Other nodes of the cluster
- **WHEN** the apiserver dials the kubelet of a core node or of a KubeEdge node, at its own port
- **THEN** the connection does not go through 2k8s-hub

#### Scenario: Local 2k8s-hub removed
- **WHEN** 2k8s-hub is removed from a control plane host
- **THEN** its rule is gone from that host, and only connections to edge kubelets from that host fail

### Requirement: An address leads to one node or to none
2k8s-hub SHALL refuse connections to an address that is the first `InternalIP` of more than one 2k8s-edge node, and SHALL
name these nodes in its log and in an event and a condition of each. A new connection SHALL go only to the node that has the
address after all changes of Nodes made before that connection. Open connections SHALL end when the hub learns that their address went to
another node.

#### Scenario: Two nodes with one address
- **WHEN** `edge-0002` reports the `InternalIP` of `edge-0001`
- **THEN** exec fails on both, and both have the condition `EdgeKubeletUnreachable` that names both

#### Scenario: One of them is gone
- **WHEN** the Node `edge-0002` is then deleted
- **THEN** exec on `edge-0001` works again

#### Scenario: Watch behind
- **WHEN** an address has moved to another node and the hub's watch does not show it yet
- **THEN** a new connection to it waits, and is refused if the watch stays behind for 5 s

### Requirement: Resource metrics of 2k8s-edge nodes
`kubectl top node` and `kubectl top pod` SHALL report 2k8s-edge nodes and their pods, where metrics-server runs on the
network of a control plane host, or goes through the hubs' HTTPS proxy for kubelets. That proxy SHALL be off by default and SHALL let
in only clients whose certificate has the one common name that is set for it.

#### Scenario: top
- **WHEN** a 2k8s-edge node has been Ready for 2 minutes
- **THEN** `kubectl top node` lists it with CPU and memory
