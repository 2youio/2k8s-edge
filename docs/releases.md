# Releases

> **About to change:** `EdgeNodeUpgrade` will be replaced by scripts for one node before the first release, see
> [the proposal](../openspec/changes/2k8s-edge-node-scripts/proposal.md). This page describes what is built today.

| Tag | Workflow | What it publishes |
|---|---|---|
| `v<version>` | `release.yaml` | GitHub release with `2k8s-kube-api-<version>-linux-{amd64,arm64}`, `SHA256SUMS`, `2k8s-hub-image.txt`, `2k8s-edge-convert-image.txt`, `2k8s-edge-licenses-<version>.tar.gz` with the licenses of what is in the binaries, the packages `2k8s-edge-node_<version>_linux_{amd64,arm64}.{deb,rpm}` with `SHA256SUMS.packages`, the manifests that [install.md](install.md) names, and, an hour or so later, `conformance-<version>.tar.gz` with the results of the [conformance tests](conformance.md); images `ghcr.io/2youio/2k8s-hub:<version>` and `2k8s-edge-convert:<version>` |
| `kubelet-v<version>` | `kubelet.yaml` | GitHub release with the upstream kubelet as `kubelet-v<version>-linux-{amd64,arm64}`, unchanged and with its signature checked, `SHA256SUMS`, and the licenses of what is in it |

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
`2k8s-hub` is public, and `2k8s-edge-convert`, which only [conversions from
KubeEdge](../deploy/kubeedge/README.md) use.

**The sums.** Nodes accept only downloads whose SHA-256 is in the ConfigMap
`2k8s-edge/edge-artifacts`. Each key is a build, as in `spec.build` of an `EdgeNodeUpgrade`; its value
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
- A build lists one version of each binary. What upgrades a cluster can take `spec.versions` from the
  file names: `kubelet: v1.34.2` and `kubeApi: 26.12.0` here.
- Add a build before the `EdgeNodeUpgrade` that names it, and keep the old one until no node needs
  to go back to it.
- Take the sums when the build is made and keep them with it. Sums read from the release at install
  time would protect against nothing.

## What an upgrade changes on a host

The binaries of the kubelet and `2k8s-kube-api`, and with the latter the systemd units of its release and
`/opt/2k8s-edge/share`, with the `join.sh` for a reset. These files are in the binary, so its sum covers them. The node
reports the new versions once it works with both; else it goes back to both of before. A new kubelet and a
new `2k8s-kube-api` first start with the units of the release before, so upgrade from one release to the next, or test the step.

## How nodes download

`2k8s-kube-api` downloads from `<releases-url>/<tag>/<file>`, directly and not through the tunnel.

- The default is `https://github.com/2youio/2k8s-edge/releases/download`. A firewall must allow
  `github.com` and `release-assets.githubusercontent.com`, where GitHub redirects to.
- `releases-url` in the ConfigMap `2k8s-edge/node-settings` names a mirror with the same paths, for all nodes;
  `RELEASES_URL` of a join does so for one until then. It must be HTTPS, with a certificate the host
  trusts, and give a `Content-Length`; with range requests, broken downloads are resumed. A drop-in of
  `2k8s-kube-api.service` with its own `--releases-url` wins: remove it, as earlier releases needed one.
  Such a release has no mirror without it.
- `HTTPS_PROXY` and `NO_PROXY` are honoured; set them in the environment of `2k8s-kube-api.service`.
  The tunnel to the hub uses them too: put the hub's host in `NO_PROXY` to keep it direct.
- The downloads of one try may take 15 minutes; the next try begins the unfinished file again. A
  kubelet of 60 MB needs about 70 kB/s. The node applies no other change while it downloads.
- A passing error, such as a broken connection or HTTP 503, is retried with growing, random pauses.
  Every error, a 404 too, is tried again after about two minutes. Meanwhile the node keeps its
  versions, and its condition `EdgeSoftwareCurrent` has the reason `FetchFailed` and the cause. A
  wrong sum is final for that upgrade: `DigestMismatch`.

## Host steps

With `spec.hostStep` an `EdgeNodeUpgrade` runs a pod of yours on each node before the node gets the versions, for what you
keep on the hosts yourself. It works for a build that changes nothing else too. [How to write
one](../deploy/host-step/README.md).

## Upgrades that restart containers

An `EdgeNodeUpgrade` cordons and drains a node, and leaves the pods of DaemonSets. It restarts only the kubelet and
`2k8s-kube-api`, and containers run on through that. For work that restarts containers as well, such as another
containerd or a reboot, set `spec.evictApplications: true`; conversions from KubeEdge always do the same:

1. After the drain, `2k8s-hub` lists the DaemonSets whose pods do not tolerate its taint in the node's
   annotation `edge.2you.io/maintenance-daemonsets`, puts the taint `edge.2you.io/maintenance:NoExecute` on, and
   waits until these pods have left. A node that is not Ready gets no taint: nobody would take its pods off.
2. After the work the taint goes. Each DaemonSet that was Ready before must be Ready again on the node.
3. After `spec.settleTime`, 90 s when unset, the annotation and the cordon go, and the next node of the group starts.

DaemonSets that a node needs for its network must tolerate the taint, without `tolerationSeconds`. If yours
tolerate another one already, name its key with `2k8s-hub`'s `--maintenance-taint`; the annotation is then
`<key>-daemonsets`. Change the flag only while no node has the taint. A node that an ended upgrade left with
the taint or the annotation goes first in its group.
