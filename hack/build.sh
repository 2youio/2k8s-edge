#!/bin/sh
# Builds the files of a release into dist/: 2k8s-kube-api with its sums, 2k8s-hub for the image, and
# the licenses of what is in both.
# The same commit gives the same bytes on every machine.
set -eu

version=${1:?usage: hack/build.sh <version>, such as 0.9.0}
if ! printf '%s\n' "$version" | grep -Eqx '[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?'; then
	echo "not a version: $version" >&2
	exit 1
fi

cd "$(dirname "$0")/.."
GOTOOLCHAIN=go$(cat .go-version)
export GOTOOLCHAIN GOWORK=off CGO_ENABLED=0 GOOS=linux GOAMD64=v1 GOARM64=v8.0 GOFLAGS=-mod=readonly GOEXPERIMENT=
rm -rf dist
mkdir dist
build() { # <file> <command> [<linker flags>]
	go build -trimpath -buildvcs=false -ldflags "-s -w -buildid= ${3-}" -o "dist/$1" "./cmd/$2"
}
for arch in amd64 arm64; do
	export GOARCH=$arch
	build "2k8s-kube-api-$version-linux-$arch" 2k8s-kube-api "-X main.version=$version"
	build "2k8s-hub-linux-$arch" 2k8s-hub
done
hack/licenses.sh dist/licenses
cd dist
# The same bytes each time, for publish.sh
tar --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner -cf - licenses |
	gzip -n >"2k8s-edge-licenses-$version.tar.gz"
sha256sum "2k8s-kube-api-$version"-linux-* >SHA256SUMS
cat SHA256SUMS
