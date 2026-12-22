# Tests on a real cluster

`run.sh` makes a cluster in Docker, installs this checkout with the preset for it, joins an edge
node, and checks a pod, a Service, `exec`, `logs -f`, `port-forward`, that a restart of the kubelet leaves
the containers alone, an outage, the reconnect and the removal. During the outage reads, DNS and the
Service must work, also after the end of a container, a restart of the node's services and one of its host.

```sh
tests/cluster/run.sh kind 1.37
tests/cluster/run.sh --sites kind 1.37 # and two more edge nodes, one in another site, one in none
tests/cluster/run.sh k3s 1.35
```

It needs Linux or a Linux VM with Docker, Go, `kubectl`, and [kind](https://kind.sigs.k8s.io) for `kind`;
about 6 GB of memory. The versions it knows are in the script. `--keep` leaves the working cluster, without
the test of the removal, and its kubeconfig in `dist/kubeconfig`; `run.sh clean` removes it.

| | |
|---|---|
| `kind` | kubeadm, no flag of the control plane changed: virtual node addresses; the edge node is in a site |
| `k3s` | the apiserver's egress selector; the edge node is in no site |
| `microk8s` | as k3s, but the snap, on the host itself: it runs only on a runner of GitHub Actions |

The edge's host is a container of kind's node image, without kubeadm, in a Docker network of its own.
A proxy in both networks is the only way between it and the core. During the outage that proxy is
paused, so packets vanish as on a broken link.

When something fails, the logs of the hub, the control plane and the edge's host are in
`dist/cluster-logs` or `$LOGS`. In CI (`.github/workflows/cluster.yaml`) they are an artifact of the run.
One more job there runs the profile `quick` of [the conformance tests](../conformance/README.md) on the
edge node. The job of MicroK8s may fail without failing the run.
