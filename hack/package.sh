#!/bin/sh
# Makes the deb and the rpm of an edge node's files, for both architectures, from what hack/build.sh <version> left
# in dist/. The same commit gives the same bytes, for publish.sh.
set -eu

version=${1:?usage: hack/package.sh <version>, the same as for hack/build.sh}
cd "$(dirname "$0")/.."
nfpm=github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.49.2
GOTOOLCHAIN=go$(cat .go-version)
SOURCE_DATE_EPOCH=946684800
# dpkg and rpm sort 26.12.0~rc0 before 26.12.0; "-" they reject or sort after it.
PACKAGE_VERSION=$(printf '%s' "$version" | sed 's/-/~/')
export GOTOOLCHAIN SOURCE_DATE_EPOCH PACKAGE_VERSION
bin=$(mktemp -d)
trap 'rm -rf "$bin"' EXIT
GOBIN=$bin GOFLAGS=-mod=mod GOWORK=off CGO_ENABLED=0 go install "$nfpm"
for ARCH in amd64 arm64; do
	export ARCH
	mkdir -p dist/package
	cp "dist/2k8s-kube-api-$version-linux-$ARCH" dist/package/2k8s-kube-api # where nfpm.yaml has it
	for type in deb rpm; do
		"$bin/nfpm" package -f deploy/packages/nfpm.yaml -p $type -t "dist/2k8s-edge-node_${version}_linux_$ARCH.$type"
	done
done
rm -r dist/package
cd dist
# Not in SHA256SUMS, which clusters take over for what nodes download
sha256sum 2k8s-edge-node_* >SHA256SUMS.packages
cat SHA256SUMS.packages
