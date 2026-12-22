#!/bin/sh
# Downloads the upstream kubelet into dist/, checks it against its published sum, and names it as
# the node agent expects. dl.k8s.io publishes the sum too: this finds damage, not a forgery.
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
for arch in amd64 arm64; do
	url=https://dl.k8s.io/release/$version/bin/linux/$arch/kubelet
	file=kubelet-$version-linux-$arch
	curl -fsSL --proto '=https' --retry 5 -o "$file" "$url"
	sum=$(curl -fsSL --proto '=https' --retry 5 "$url.sha256")
	echo "$sum  $file" | tee -a SHA256SUMS
done
sha256sum -c SHA256SUMS
