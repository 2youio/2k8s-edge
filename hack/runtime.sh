#!/bin/sh
# Prints the sums of upstream's containerd and runc for the ConfigMap edge-artifacts, once it has checked who made
# the files. Nodes download them from the same releases.
set -eu

usage() {
	echo "usage: hack/runtime.sh containerd-<version>|runc-<version>..., such as containerd-2.3.8 runc-1.5.3" >&2
	exit 1
}
[ $# -gt 0 ] || usage
for release; do
	printf '%s\n' "$release" | grep -Eqx '(containerd|runc)-[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?' || usage
done

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

fetch() { curl -fsSL --proto '=https' --retry 5 -o "$2" "$1"; } # <url> <file>

# The build of a tag in containerd's own repository, by its release workflow.
containerd() { # <version>
	for arch in amd64 arm64; do
		file=containerd-$1-linux-$arch.tar.gz
		fetch "https://github.com/containerd/containerd/releases/download/v$1/$file" "$tmp/files/$file"
		gh attestation verify "$tmp/files/$file" --repo containerd/containerd --deny-self-hosted-runners \
			--signer-workflow containerd/containerd/.github/workflows/release.yml --source-ref "refs/tags/v$1" >&2
	done
}

# Those who may sign runc: the keys of runc.keyring in its repository.
signers='C9C370B246B09F6DBCFC744C34401015D1D2D386
C2428CD75720FACDCF76B6EA17DE5ECB75A1100E
C020EA876CE4E06C7AB95AEF49524C6F9F638F1A'

runc() { # <version>
	fetch "https://raw.githubusercontent.com/opencontainers/runc/v$1/runc.keyring" "$tmp/keyring"
	gpg --batch -q --import "$tmp/keyring"
	for arch in amd64 arm64; do
		url=https://github.com/opencontainers/runc/releases/download/v$1/runc.$arch
		file=$tmp/files/runc-$1-linux-$arch # its own name has no version
		fetch "$url" "$file"
		fetch "$url.asc" "$tmp/asc"
		gpg --batch --status-fd 3 --verify "$tmp/asc" "$file" 3>"$tmp/status"
		signer=$(sed -n 's/^\[GNUPG:\] VALIDSIG .* //p' "$tmp/status")
		printf '%s\n' "$signers" | grep -qxF "${signer:-none}" || {
			echo "$url is signed by ${signer:-nobody}, who is not one of those that sign runc" >&2
			exit 1
		}
	done
}

export GNUPGHOME="$tmp/gnupg"
mkdir -m 700 "$GNUPGHOME" "$tmp/files"
for release; do
	"${release%%-*}" "${release#*-}"
done
cd "$tmp/files"
sha256sum -- *
