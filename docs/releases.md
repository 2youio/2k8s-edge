# Releases

| Tag | Workflow | What it publishes |
|---|---|---|
| `v<version>` | `release.yaml` | GitHub release with `2k8s-kube-api-<version>-linux-{amd64,arm64}`, `SHA256SUMS`, `2k8s-hub-image.txt`, `2k8s-edge-licenses-<version>.tar.gz` with the licenses of what is in the binaries, the packages `2k8s-edge-node_<version>_linux_{amd64,arm64}.{deb,rpm}` with `SHA256SUMS.packages`, the manifests that [install.md](install.md) names, and, an hour or so later, `conformance-<version>.tar.gz` with the results of the [conformance tests](conformance.md); image `ghcr.io/2youio/2k8s-hub:<version>` |
| `kubelet-v<version>` | `kubelet.yaml` | GitHub release with the upstream kubelet as `kubelet-v<version>-linux-{amd64,arm64}`, unchanged and with its signature checked, `SHA256SUMS`, and the licenses of what is in it |

containerd and runc are not published here: [nodes get them from their own projects](#how-nodes-download).

Versions are `<year>.<month>.<patch>`, such as 26.12.0; no part has a leading zero.

A workflow that failed can be run again on the same tag: it finishes the release, and replaces
nothing that is published. A mistake gets a new version. `hack/build.sh <version>` gives the same
binaries on any machine, with the Go version in `.go-version`.

## What a cluster needs

**The image.** The released manifests name it with its digest. In `deploy/` it is the placeholder
`2k8s-hub`: replace it by the line in `2k8s-hub-image.txt`, with kustomize:

```yaml
images:
  - name: 2k8s-hub
    newName: ghcr.io/2youio/2k8s-hub
    digest: sha256:<digest>
```

GHCR may make a package private when it is first published: after the first release, check that
`2k8s-hub` is public.

**The sums.** Nodes accept only downloads whose SHA-256 is in the ConfigMap
`2k8s-edge/edge-artifacts`. Each key is a build, as in `--build` of [`upgrade-node.sh`](#upgrading-a-node); its value
is the `SHA256SUMS` of the build's `2k8s-kube-api` and of its kubelet, one after the other. A
binary that is already on the node, from an earlier download or the installer, is used even when its
sum cannot be read.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: edge-artifacts
  namespace: 2k8s-edge
data:
  "2027.01": |
    <sha256>  2k8s-kube-api-26.12.0-linux-amd64
    <sha256>  2k8s-kube-api-26.12.0-linux-arm64
    <sha256>  kubelet-v1.34.2-linux-amd64
    <sha256>  kubelet-v1.34.2-linux-arm64
```

- The format is that of `sha256sum`: 64 lower-case hex digits, two spaces, the file name. An empty
  or other line, or a name that is there twice, makes the whole build invalid.
- For a build with another containerd or runc, add the lines that `hack/runtime.sh containerd-2.3.8 runc-1.5.3` prints. It downloads
  both from their projects and checks who made them: containerd's build attestation, and runc's signatures by its maintainers. It needs `curl`,
  `gpg` and `gh` with a login. Add the lines as printed: runc's file has another name in its release.
- A build lists one version of each binary. What upgrades a cluster can take the versions from the
  file names: `--kubelet v1.34.2` and `--kube-api 26.12.0` here.
- Add a build before the first node gets it, and keep the old one until no node needs
  to go back to it.
- Take the sums when the build is made and keep them with it. Sums read from the release at install
  time would protect against nothing.

## What an upgrade changes on a host

The binaries of the kubelet and `2k8s-kube-api`, and with the latter the systemd units of its release and
`/opt/2k8s-edge/share`, with the `join.sh` for a reset. These files are in the binary, so its sum covers them. The node
reports the new versions once it works with both; else it goes back to both of before. A new kubelet and a
new `2k8s-kube-api` first start with the units of the release before, so upgrade from one release to the next, or test the step.

### containerd and runc

A node keeps the containerd and the runc of its host unless [`upgrade-node.sh`](#upgrading-a-node) names others, either or both. As containers may be started again, all pods go off first:

```sh
upgrade-node.sh --node edge-0001 --build 2027.03 --kubelet v1.37.2 --kube-api 27.3.0 \
    --containerd 2.3.8 --runc 1.5.3 --drain --evict-daemonsets edge.2you.io/maintenance
```

They go beside the host's own files, and a drop-in of `containerd.service` starts them with the host's own arguments and config.
From then on the node keeps them, also when an upgrade names neither. `--containerd host --runc host` gives it its own back.

- **Two upgrades the first time**: the node agent of an earlier release cannot do it. The script refuses such a node until an upgrade without them has given it this `2k8s-kube-api`.
- **Refused before anything stops**, with exit code 3 and the reason: a host whose containerd others use too, such as Docker; no `containerd.service`,
  or one without `KillMode=process`; a config that the new version does not read, or in which it sees another cgroup driver, or that names `runc` or the
  shim with a full path; a version that is neither of the same minor version nor the next one, except 1.7 to 2.0 or 2.3; a disk with less than 256 MiB free beside a tenth of its size.
- **containerd 2.3 needs glibc 2.34**, as Ubuntu 22.04 and Debian 12 have.
- **If no pod can be started** with the new ones within 5 minutes, or the new kubelet or `2k8s-kube-api` of the same upgrade fails, the node goes back to those of before by itself.
- **Going back from 2.x to 1.7 restarts** the containers that were started since. Others run on, as they do on the way there. The node's condition says so.
  A way back to 2.x restarts none.
- `--node-timeout` must allow for the downloads, 46 MB more than without, and for up to 5 minutes for each way.
  When the script ends with 4, it lets the pods back, and the node may still change its containerd with them.

## How nodes download

`2k8s-kube-api` downloads directly and not through the tunnel, by default from the releases on GitHub: of `2youio/2k8s-edge`, [`containerd/containerd`](https://github.com/containerd/containerd/releases)
and [`opencontainers/runc`](https://github.com/opencontainers/runc/releases). A firewall must allow `github.com` and `release-assets.githubusercontent.com`, where GitHub redirects to.

- `releases-url` in the ConfigMap `2k8s-edge/node-settings` names a mirror, for all nodes; `RELEASES_URL` of a join does so for one until then.
  **Nodes then get everything from it**, as `<releases-url>/<tag>/<file>`, with the names that the sums have:

  | File in the mirror | It is |
  |---|---|
  | `v26.12.0/2k8s-kube-api-26.12.0-linux-amd64` | that of the release |
  | `kubelet-v1.34.2/kubelet-v1.34.2-linux-amd64` | that of the release |
  | `containerd-2.3.8/containerd-2.3.8-linux-amd64.tar.gz` | that of containerd's release `v2.3.8` |
  | `runc-1.5.3/runc-1.5.3-linux-amd64` | `runc.amd64` of runc's release `v1.5.3` |

- A mirror must be HTTPS, with a certificate the host
  trusts, and give a `Content-Length`; with range requests, broken downloads are resumed. A drop-in of
  `2k8s-kube-api.service` with its own `--releases-url` wins.
- `HTTPS_PROXY` and `NO_PROXY` are honoured; set them in the environment of `2k8s-kube-api.service`.
  The tunnel to the hub uses them too: put the hub's host in `NO_PROXY` to keep it direct.
- The downloads of one try may take 15 minutes; the next try begins the unfinished file again. A
  kubelet of 60 MB needs about 70 kB/s. The node applies no other change while it downloads.
- A passing error, such as a broken connection or HTTP 503, is retried with growing, random pauses.
  Every error, a 404 too, is tried again after about two minutes. Meanwhile the node keeps its
  versions, and its condition `EdgeSoftwareCurrent` has the reason `FetchFailed` and the cause. A
  wrong sum is final for that upgrade: `DigestMismatch`.

## Upgrading a node

`scripts/upgrade-node.sh` in `2k8s-edge-deploy-<version>.tar.gz` gives one node the versions of a build, and waits until it works with
them. It needs `kubectl` and a shell, and no way to the host: the node agent does the work there. Which nodes, how many
at a time and when to stop is up to you; 2k8s-edge has no rolling upgrade of its own.

```sh
upgrade-node.sh --node edge-0001 --build 2027.01 --kubelet v1.34.2 --kube-api 26.12.0 --drain
```

It cordons the node, drains it if told to, sets the target, waits until the node reports the versions and is `Ready`, sets the
label `2you.io/version` to the build, and uncordons. A node that was cordoned before stays so. A node that has the versions
already only gets the label.

| Option | |
|---|---|
| `--id` | names the run: 1 to 128 of `A-Z a-z 0-9 . _ : / -`. A run that was killed is taken over by any later one. With the id of a run whose target has failed on the node, the script ends with 3 at once; a new id tries it again. Without one it makes one |
| `--drain` | `kubectl drain` first, with `--ignore-daemonsets` and `--delete-emptydir-data`, if a version changes. An upgrade without `--containerd` and `--runc` restarts no container and does not need it |
| `--drain-timeout` | 10m; how long pods may take to leave, for PodDisruptionBudgets too |
| `--node-timeout` | 20m; for the host step, and then again for the versions. The downloads and a way back must fit |
| `--evict-daemonsets <key>` | takes the pods of DaemonSets off too, [as below](#work-that-restarts-containers). Needs `--drain` |
| `--containerd <version>`, `--runc <version>` | [another containerd or runc](#containerd-and-runc) than the host's own, or `host` for that. Need `--drain` and `--evict-daemonsets`, and do not go with `--repair` |
| `--settle` | 30s; how long those DaemonSets must then stay Ready |
| `--host-step <revision>` | runs [a pod of yours](../deploy/host-step/README.md) on the node before it gets the versions; `--host-step-template <namespace>/<name>` if it is not `2k8s-edge-host/host-step` |
| `--repair` | goes on with a node that has a tunnel but is not `Ready`. It then neither drains nor runs the host step first |
| `--no-wait` | sets the target and ends with 4, for a node that is offline too. Nothing is cordoned; run the script again later for the label |

On stdout there are only lines `key=value`: `state`, `node`, `id`, and `reason` as the last. What it waits for is on stderr. Ignore keys
that you do not know.

| Exit code | `state` | |
|---|---|---|
| 0 | `done` | the node has the versions, or had them |
| 1 | `unknown` | anything else, such as an apiserver that does not answer |
| 2 | `refused` | wrong options, a build or version without sums, no 2k8s-edge node; nothing was changed |
| 3 | `failed` | the node has the versions of before, or was asked to go back to them. `reason` says why |
| 4 | `unfinished` | out of time or stopped; the node may still be at work. Run it again |
| 5 | `unreachable` | no tunnel, or not `Ready`; this run has changed nothing. If an earlier one has set the target, it first waits 6 minutes for the tunnel |

You can stop it at any time. After TERM or INT it takes off its cordon and its taint. After KILL they stay, and the next run
takes over; `upgrade-node.sh release --node <name> --id <id>` only takes them off, for the last step of a pipeline.

Without a pipeline a loop does, here for the nodes of a selector, one after the other, until one fails:

```sh
for node in $(kubectl get nodes -l capability.2you.io/edge-agent=2k8s-edge -o 'jsonpath={.items[*].metadata.name}'); do
    code=0
    ./upgrade-node.sh --node "$node" --build 2027.01 --kubelet v1.34.2 --kube-api 26.12.0 || code=$?
    case $code in
    0) ;;
    5) echo "$node is offline: later" ;;
    *) break ;;
    esac
done
```

**Rights.** The script has those of its `kubectl`: get and patch `nodes`, get the ConfigMap `2k8s-edge/edge-artifacts`; with `--drain` list `pods` and create
`pods/eviction` in all namespaces, and get `daemonsets`; for a host step get the PodTemplate, and create, get and list `jobs` and list `pods` in
its namespace. Whoever may create those Jobs is root on every node.

A target that has failed on a node is not tried again until it changes. The script puts back the versions of before as the target when it ends with 3. To write targets
in another way, set the annotation `edge.2you.io/target-version` to
`{"upgrade":"<id>","build":"<build>","kubelet":"<version>","kubeApi":"<version>"}`, with `containerd` and `runc` if they are to change, and see the condition `EdgeSoftwareCurrent`.

## Work that restarts containers

An upgrade without `--containerd` and `--runc` restarts only the kubelet and `2k8s-kube-api`, and containers run on through that. If your host step restarts containers
as well, for a reboot, take all pods off first, with `--drain --evict-daemonsets edge.2you.io/maintenance`:

1. After the drain, the script lists the DaemonSets whose pods do not tolerate the taint in the node's annotation `<key>-daemonsets`, puts the
   taint `<key>:NoExecute` on, and waits until these pods have left.
2. After the work the taint goes. Each DaemonSet that was Ready before must be Ready again on the node, and stay so for `--settle`.

For a host step alone, with the versions that the node has, the script takes no pod off: do that yourself. DaemonSets that a node needs for its network must tolerate the taint, without `tolerationSeconds`. If yours
tolerate another one already, name its key. A taint with this key that is not the script's makes it refuse the node.
