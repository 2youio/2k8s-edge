# Releases

| Tag | Workflow | What it publishes |
|---|---|---|
| `v<version>` | `release.yaml` | GitHub release with `2k8s-kube-api-<version>-linux-{amd64,arm64}`, `SHA256SUMS`, `2k8s-hub-image.txt` and the manifests that [install.md](install.md) names; image `ghcr.io/2youio/2k8s-hub:<version>` |
| `kubelet-v<version>` | `kubelet.yaml` | GitHub release with the upstream kubelet as `kubelet-v<version>-linux-{amd64,arm64}`, and `SHA256SUMS` |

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
    <sha256>  2k8s-kube-api-0.9.0-linux-amd64
    <sha256>  2k8s-kube-api-0.9.0-linux-arm64
    <sha256>  kubelet-v1.34.2-linux-amd64
    <sha256>  kubelet-v1.34.2-linux-arm64
```

- The format is that of `sha256sum`: 64 lower-case hex digits, two spaces, the file name. An empty
  or other line, or a name that is there twice, makes the whole build invalid.
- A build lists one version of each binary. What upgrades a cluster can take `spec.versions` from the
  file names: `kubelet: v1.34.2` and `kubeApi: 0.9.0` here.
- Add a build before the `EdgeNodeUpgrade` that names it, and keep the old one until no node needs
  to go back to it.
- Take the sums when the build is made and keep them with it. Sums read from the release at install
  time would protect against nothing.

## How nodes download

`2k8s-kube-api` downloads from `<releases-url>/<tag>/<file>`, directly and not through the tunnel.

- The default is `https://github.com/2youio/2k8s-edge/releases/download`. A firewall must allow
  `github.com` and `release-assets.githubusercontent.com`, where GitHub redirects to.
- `-releases-url` names a mirror with the same paths. It must be HTTPS, with a certificate the host
  trusts, and give a `Content-Length`; with range requests, broken downloads are resumed.
- `HTTPS_PROXY` and `NO_PROXY` are honoured; set them in the environment of `2k8s-kube-api.service`.
  The tunnel to the hub uses them too: put the hub's host in `NO_PROXY` to keep it direct.
- The downloads of one try may take 15 minutes; the next try begins the unfinished file again. A
  kubelet of 60 MB needs about 70 kB/s. The node applies no other change while it downloads.
- A passing error, such as a broken connection or HTTP 503, is retried with growing, random pauses.
  Every error, a 404 too, is tried again after about two minutes. Meanwhile the node keeps its
  versions, and its condition `EdgeSoftwareCurrent` has the reason `FetchFailed` and the cause. A
  wrong sum is final for that upgrade: `DigestMismatch`.
