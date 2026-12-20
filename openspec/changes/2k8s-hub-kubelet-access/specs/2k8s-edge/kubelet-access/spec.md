## ADDED Requirements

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
- **THEN** exec, logs and port-forward fail at once with an error naming the node, not after a timeout of minutes

### Requirement: TLS between the apiserver and the kubelet is end to end
The kubelet's serving TLS SHALL terminate at the kube-apiserver; 2k8s-hub and `2k8s-kube-api`
SHALL only copy bytes. The kubelet SHALL authenticate and authorize the apiserver's client
certificate as it does on a core node.

#### Scenario: Anonymous kubelet access
- **WHEN** a stream reaches the kubelet without the apiserver's client certificate
- **THEN** the kubelet refuses it with 401

### Requirement: The apiserver's egress goes through the local 2k8s-hub
Each core node's kube-apiserver SHALL send its `cluster` egress through the 2k8s-hub on the same
node. 2k8s-hub SHALL send targets naming a 2k8s-edge node into that node's tunnel, and SHALL dial
every other target directly, so webhooks, service and pod proxies and KubeEdge nodes keep working.

#### Scenario: Webhook
- **WHEN** the apiserver calls an admission webhook whose Service runs on a core node
- **THEN** the call succeeds through 2k8s-hub's direct dial

#### Scenario: KubeEdge node in the same cluster
- **WHEN** an operator runs `kubectl logs` on a pod of a KubeEdge node
- **THEN** it works as before this change

#### Scenario: Local 2k8s-hub down
- **WHEN** the 2k8s-hub on one core node is not running
- **THEN** only that node's apiserver loses its cluster egress, and the NLB health check takes that apiserver out until 2k8s-hub is back

### Requirement: Resource metrics of 2k8s-edge nodes
`kubectl top node` and `kubectl top pod` SHALL report 2k8s-edge nodes and their pods.

#### Scenario: top
- **WHEN** a 2k8s-edge node has been Ready for 2 minutes
- **THEN** `kubectl top node` lists it with CPU and memory
