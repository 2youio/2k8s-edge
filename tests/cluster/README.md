# Tests on a real cluster

`run.sh` makes a cluster in Docker, installs this checkout, joins an edge
node, and checks a pod, a Service, `exec`, `logs -f`, `attach`, `port-forward`, `kubectl top`, a client in a pod with in-cluster config, a webhook and an aggregated API in a pod on the edge, that a restart of the kubelet leaves
the containers alone, an outage, the reconnect and the removal. During the outage reads, in-cluster config, `kubectl api-resources` and `explain`, DNS and the
Service must work, also after the end of a container, a restart of the node's services and one of its host.
Online and offline, `tests/apidiff` sends the same requests to the apiserver and to `2k8s-kube-api`, and fails at a difference that its list
does not have.

```sh
tests/cluster/run.sh kind 1.37
tests/cluster/run.sh --sites kind 1.37 # and two more edge nodes, see below
tests/cluster/run.sh k3s 1.34
tests/cluster/run.sh --with calico kind 1.37
tests/cluster/run.sh --with calico-ipam kind 1.37
tests/cluster/run.sh --with containerd kind 1.37
tests/cluster/run.sh --with hubs kind 1.37
tests/cluster/run.sh --with outage kind 1.37
tests/cluster/run.sh --with upgrade kind 1.37
tests/cluster/run.sh --with kubeedge kind 1.32
```

It needs Linux or a Linux VM with Docker, Go, `kubectl`, `openssl`, `curl`, and [kind](https://kind.sigs.k8s.io) for `kind`;
about 6 GB of memory, and more for `--with hubs`. The versions it knows are in the script. `--keep` leaves the working cluster, without
the test of the removal, and its kubeconfig in `dist/kubeconfig`; `run.sh clean` removes it.
`CLUSTER_NAME` names the containers and networks, for two runs on one host, each in a checkout of its own.
On a host whose uplink has an MTU below 1500, set `DOCKER_MTU` to it, and `KIND_EXPERIMENTAL_DOCKER_NETWORK` to a network made with that MTU.

`link.sh` acts on a cluster that `--keep` has left: `cut` the link, which waits until the nodes have noticed, and `restore` it, `restart-services` and `restart-host` of an edge
node, and `crictl` on it. [The tests with other projects' apps](../apps/README.md) call it.

| | |
|---|---|
| `kind` | kubeadm, no flag of the control plane changed; the edge node is in a site |
| `k3s` | k3s without its own egress selector; the edge node is in no site |
| `microk8s` | the snap, on the host itself: it runs only on a runner of GitHub Actions |

The edge's host is a container of kind's node image, without kubeadm, in a Docker network of its own.
A proxy in both networks is the only way between it and the core. During the outage that proxy is
paused, so packets vanish as on a broken link.

`--sites` adds one edge node in another site, joined with the deb package, and one in none, and looks at the endpoints that each shows. The one in
none then moves to the first node's site: both show the endpoints of both, but the pods of one reach the other's only once the hosts
have routes, which here stand for a CNI that connects them. Then it moves to the other site. No pod restarts for that, and
the hub's token can change nothing of a Service but the annotation it needs. At last two nodes have the same address.

`--with` runs another test in place of the outage and what follows it, and not with `--sites`:

| | |
|---|---|
| `calico` | the edge's pods are on Calico's network, with addresses of the node's podCIDR. The edge's host restarts during an outage, and has one interface less since: calico-node must become ready, and the pods must start and reach each other. After the reconnect the core has the present interfaces. Only with `kind` |
| `calico-ipam` | two edge nodes, whose pods have addresses of Calico's own IPAM. In an outage one host restarts and all other pods get new sandboxes, some several times, and the core frees the address of a pod that runs: no two pods may have one address, and within a minute of the reconnect the core has what the nodes have given. A pod from just before an outage keeps its address though the core has only the annotation of its first sandbox. Then a node's block is given to another node during an outage: the node writes nothing over it, its condition says so, and is cleared. After the first pod of a pool has claimed a block, an outage begins at once, and another pod gets an address of it. A pod that gets an address offline of a second block, empty on the core, keeps it with a long `leakGracePeriod`; with a short one the loss is reported. At last a Node is deleted during an outage: the hub refuses the node until it has joined again. It does so without a podCIDR, with `--pod-cidrs=none`: Services, `kubernetes.default` and a restart of its host in an outage must work. Only with `kind` |
| `conformance` | no test of its own: a second edge node in the same site, with routes between the pods of both, as [the conformance tests](../conformance/README.md) and [the apps](../apps/README.md) need. Only with `--keep` and `kind` |
| `containerd` | two more edge nodes, whose hosts have containerd 1.7 and 2.2, both get 2.3 and another `runc`, go back, and get them again, with the power cut on one of them. Refused: a containerd that others use too. Rolled back: a containerd that does not start, and a `runc` that does not work. Containers run on, but for those that 1.7 cannot take over from 2.3; the shims these leave end, and those of others stay. At last `upgrade-node.sh` gives a node its own back, and fails with one that does not start. Only with `kind`, on amd64 |
| `hubs` | three control plane nodes, and an address that leads to each hub in turn. `exec` works from each apiserver, through a peer where the hub has no tunnel. Then the hub that leads the controllers is killed, then the one with the tunnel: the edge has another within 40 s, and an edge of another hub notices nothing. A rolling upgrade leaves no edge without a tunnel for more than 60 s. A control plane node goes down: a tunnel again within 3 minutes. `kubectl top` here goes through `--kubelet-proxy-listen` |
| `outage` | an outage in which the core evicts the pod of a Deployment that opted out of autonomy, but replaces no other; a token that the node sees first offline is accepted. Then one in which the kubelet's certificate expires: the node gets no tunnel, comes back with a new token as the same Node, and no container is started again |
| `upgrade` | settings for all nodes: a mirror, an address without a hub, which must change nothing, and another name of the hubs. Then `upgrade-node.sh` to a new `2k8s-kube-api` with other systemd units; a config of the kubelet that does not work, which must roll back, and another; another kubelet, and the one of before. Then a `2k8s-kube-api` whose unit does not work, and one that does not start; both must roll back, and no container may change. Then host steps: one alone, the same again, one that fails. At last the version of before, with the pods of DaemonSets taken off and the script killed in the middle and run again |
| `kubeedge` | two edge nodes of one site join KubeEdge with `keadm`, and one stays there: both must show the endpoints of both, and not the control plane's, before and after each switch. The other one comes with the cgroup driver `cgroupfs` and a podCIDR of kube-controller-manager's, which its site's range does not have. `convert.sh` must refuse a wrong checksum; `node.sh renew` is killed and run again; a switch that is killed must go back, and so must one whose host is started again, in both directions; then the node goes there, back and there again, and gets the host's own containerd back after `upgrade-node.sh` has put another there, and three more times without a pause, once with the hub killed in the middle. No pod may stay `Terminating` |

The last two get their binaries from a container that serves them as a release would; `kubeedge` also runs
`keadm` on this host.

When something fails, the logs of the hub, the control plane and the edge's host are in
`dist/cluster-logs` or `$LOGS`. In CI (`.github/workflows/cluster.yaml`) they are an artifact of the run.
Two more jobs there run the profile `quick` of [the conformance tests](../conformance/README.md) on the
edge node, with the oldest and the newest Kubernetes.
