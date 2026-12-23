#!/bin/sh
# Installs the packages of hack/package.sh <version> on the distributions they are for, in Docker, and removes them.
set -eu

version=${1:?usage: tests/packages/run.sh <version>}
cd "$(dirname "$0")/../.."
arch=$(docker version --format '{{.Server.Arch}}')
name=2k8s-edge-node_${version}_linux_$arch

# What must be so wherever it is installed. $1 is the version. Images of Ubuntu leave out documentation.
# shellcheck disable=SC2016 # for the shell in the container
installed='
set -eu
[ "$(2k8s-edge-node version)" = "$1" ]
if 2k8s-edge-node join NODE_NAME=x 2>/tmp/out; then exit 1; fi
grep -q "HUB_URL is required" /tmp/out
if 2k8s-edge-node 2>/tmp/out; then exit 1; fi
grep -q ^usage: /tmp/out
2k8s-edge-node convert status >/tmp/out && exit 1 || [ $? = 2 ]
grep -qx state=none /tmp/out
command -v containerd ip iptables umount cmp >/dev/null
grep -qs "path-exclude.*/doc" /etc/dpkg/dpkg.cfg.d/* || [ -s /usr/share/doc/2k8s-edge-node/README.md ]
grep -qs "path-exclude.*/doc" /etc/dpkg/dpkg.cfg.d/* || [ -s /usr/share/doc/2k8s-edge-node/licenses/go/LICENSE ]
[ ! -e /opt/2k8s-edge ]
[ ! -e /etc/systemd/system/kubelet.service ]
'
removed='[ ! -e /usr/lib/2k8s-edge ] && [ ! -e /usr/sbin/2k8s-edge-node ] && [ ! -e /usr/share/doc/2k8s-edge-node ]'

try() { # <image> <type> <install and remove>
	echo "=== $1"
	for pause in 5 20 60 0; do # registries limit anonymous pulls
		! docker pull --quiet "$1" || break
		[ $pause -gt 0 ] || exit 1
		sleep $pause
	done
	docker run --rm -v "$PWD/dist/$name.$2:/$name.$2:ro" -e DEBIAN_FRONTEND=noninteractive "$1" \
		sh -xeuc "${3%%REMOVE*}
sh -c '$installed' sh $version
${3##*REMOVE}
$removed" >"dist/package-test.log" 2>&1 || {
		tr '\r' '\n' <dist/package-test.log | tail -n 60
		echo "FAILED: $1" >&2
		exit 1
	}
}
for image in debian:12 ubuntu:22.04 ubuntu:26.04; do
	try "mirror.gcr.io/library/$image" deb "apt-get update
apt-get install -y --no-install-recommends /$name.deb
dpkg --compare-versions 26.12.0~rc1-1 lt 26.12.0-1
REMOVE
apt-get purge -y 2k8s-edge-node"
done
try registry.fedoraproject.org/fedora:43 rpm "dnf install -y --setopt=install_weak_deps=False /$name.rpm
rpm -ql 2k8s-edge-node | grep -v /licenses/
[ \"\$(rpm --eval '%{lua: print(rpm.vercmp(\"26.12.0~rc1\", \"26.12.0\"))}')\" = -1 ]
REMOVE
dnf remove -y 2k8s-edge-node"
echo "the packages work"
