#!/bin/sh
# Downloads the upstream kubelet into dist/, checks the signature of Kubernetes' release process
# with cosign, and names it as the node agent expects. Adds the licenses of what is in it.
set -eu

version=${1:?usage: hack/kubelet.sh <version>, such as v1.34.2}
if ! printf '%s\n' "$version" | grep -Eqx 'v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?'; then
	echo "not a Kubernetes version: $version" >&2
	exit 1
fi

cd "$(dirname "$0")/.."
rm -rf dist
mkdir dist
cd dist
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# fetch <path in the release> <file>: downloads it and checks who signed it.
# https://kubernetes.io/docs/tasks/administer-cluster/verify-signed-artifacts/
fetch() {
	for ext in '' .sig .cert; do
		curl -fsSL --proto '=https' --retry 5 -o "$tmp/file$ext" "https://dl.k8s.io/release/$version/$1$ext"
	done
	cosign verify-blob "$tmp/file" --signature "$tmp/file.sig" --certificate "$tmp/file.cert" \
		--certificate-identity krel-staging@k8s-releng-prod.iam.gserviceaccount.com \
		--certificate-oidc-issuer https://accounts.google.com
	mv "$tmp/file" "$2"
}

for arch in amd64 arm64; do
	fetch "bin/linux/$arch/kubelet" "kubelet-$version-linux-$arch"
done
sha256sum kubelet-* | tee SHA256SUMS

# Not in SHA256SUMS, which lists what nodes download. The same bytes each time, for publish.sh.
fetch kubernetes-src.tar.gz "$tmp/src.tar.gz"
tar -xzf "$tmp/src.tar.gz" -C "$tmp" LICENSE LICENSES
tar -C "$tmp" --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner --mode=u=rwX,go=rX -cf - LICENSE LICENSES |
	gzip -n >"kubelet-$version-licenses.tar.gz"
