#!/bin/sh
# Downloads upstream's containerd or runc into dist/, checks who made it, and names it as the node agent
# expects. Adds the licenses of what is in it, and for runc the sources of the libraries under the LGPL.
set -eu

tag=${1:-}
if ! printf '%s\n' "$tag" | grep -Eqx '(containerd|runc)-[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?'; then
	echo "usage: hack/runtime.sh containerd-<version>|runc-<version>, such as containerd-2.3.8" >&2
	exit 1
fi
name=${tag%%-*}
version=${tag#*-}

cd "$(dirname "$0")/.."
rm -rf dist
mkdir dist
cd dist
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

fetch() { curl -fsSL --proto '=https' --retry 5 -o "$2" "$1"; } # <url> <file>

# The build of a tag in containerd's own repository, by its release workflow.
containerd() {
	url=https://github.com/containerd/containerd
	for arch in amd64 arm64; do
		file=containerd-$version-linux-$arch.tar.gz # not the static one, which has parts of glibc in it
		fetch "$url/releases/download/v$version/$file" "$file"
		commit=$(gh attestation verify "$file" --repo containerd/containerd --deny-self-hosted-runners \
			--signer-workflow containerd/containerd/.github/workflows/release.yml --source-ref "refs/tags/v$version" \
			--format json --jq '.[0].verificationResult.signature.certificate.sourceRepositoryDigest')
		case $commit in *[!0-9a-f]* | '') echo "$file: no commit in its attestation" >&2 && exit 1 ;; esac
		tar -tzf "$file" bin/containerd bin/containerd-shim-runc-v2 bin/ctr >/dev/null # what nodes take of it
	done
	git init -q "$tmp/src"
	git -C "$tmp/src" fetch -q --depth 1 "$url" "$commit"
	git -C "$tmp/src" checkout -q FETCH_HEAD
}

# Those who may sign runc: the keys of runc.keyring in its repository.
signers='C9C370B246B09F6DBCFC744C34401015D1D2D386
C2428CD75720FACDCF76B6EA17DE5ECB75A1100E
C020EA876CE4E06C7AB95AEF49524C6F9F638F1A'

# signed downloads a file of runc's release, and checks its signature.
signed() { # <file of the release> <file>
	fetch "$url/$1" "$2"
	fetch "$url/$1.asc" "$tmp/asc"
	gpg --batch --status-fd 3 --verify "$tmp/asc" "$2" 3>"$tmp/status" || exit 1
	signer=$(sed -n 's/^\[GNUPG:\] VALIDSIG .* //p' "$tmp/status")
	printf '%s\n' "$signers" | grep -qxF "${signer:-none}" || {
		echo "$1 is signed by ${signer:-nobody}, who is not one of those that sign runc" >&2
		exit 1
	}
}

runc() {
	url=https://github.com/opencontainers/runc/releases/download/v$version
	GNUPGHOME=$tmp/gnupg
	export GNUPGHOME
	mkdir -m 700 "$GNUPGHOME"
	fetch "https://raw.githubusercontent.com/opencontainers/runc/v$version/runc.keyring" "$tmp/keyring"
	gpg --batch -q --import "$tmp/keyring"
	for arch in amd64 arm64; do
		signed "runc.$arch" "runc-$version-linux-$arch"
	done
	signed "runc-$version.tar.xz" "$tmp/src.tar.xz"
	mkdir "$tmp/src"
	tar -xJf "$tmp/src.tar.xz" -C "$tmp/src" --strip-components=1
	# The signed source has the sums of the libraries that are linked in.
	chmod 755 runc-*-linux-amd64
	"./runc-$version-linux-amd64" --version >"$tmp/version"
	for lib in libseccomp:tar.gz:build-seccomp.sh libpathrs:tar.xz:build-libpathrs.sh; do
		script=$tmp/src/script/${lib##*:}
		ext=${lib#*:} ext=${ext%:*} lib=${lib%%:*}
		used=$(sed -n "s/^$lib: *//p" "$tmp/version")
		[ -n "$used" ] || continue
		file=$lib-$used.$ext
		fetch "$url/$file" "$file"
		sum=$(sha256sum "$file" | cut -d' ' -f1)
		grep -qF "$sum" "$script" || {
			echo "$file is not what runc was built with" >&2
			exit 1
		}
	done
}

"$name"
# Only what nodes download.
sha256sum "$name-$version"-linux-* | tee SHA256SUMS

# The same bytes each time, for publish.sh.
(cd "$tmp/src" && find . -type f \( -iname 'LICEN[SC]E*' -o -iname 'NOTICE*' -o -iname 'COPYING*' -o -iname 'PATENTS*' \) ! -name '*.go') >"$tmp/licenses"
[ -s "$tmp/licenses" ]
tar -C "$tmp/src" --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner --mode=u=rwX,go=rX --verbatim-files-from -T "$tmp/licenses" -cf - |
	gzip -n >"$name-$version-licenses.tar.gz"
