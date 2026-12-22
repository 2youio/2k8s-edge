#!/bin/sh
# Puts into <directory> the licenses of all that is in the binaries of ./cmd: this project's, Go's and
# each module's, with its notices. Fails for a module without one.
set -eu

out=${1:?usage: hack/licenses.sh <directory>}
mkdir -p "$out"
out=$(cd "$out" && pwd)
cd "$(dirname "$0")/.."
cp LICENSE "$out/LICENSE"
mkdir -p "$out/go"
cp "$(go env GOROOT)/LICENSE" "$out/go/LICENSE"

list=$(mktemp)
trap 'rm -f "$list"' EXIT
for arch in amd64 arm64; do
	GOOS=linux GOARCH=$arch CGO_ENABLED=0 go list -deps \
		-f '{{with .Module}}{{if not .Main}}{{.Path}}	{{.Dir}}	{{$.Dir}}{{end}}{{end}}' ./cmd/...
done | sed '/^$/d' | sort -u >"$list"
[ -s "$list" ]

# A package may have a license of its own: look in its directory and all above it in the module.
while IFS='	' read -r module root dir; do
	while :; do
		for file in "$dir"/LICEN[SC]E* "$dir"/COPYING* "$dir"/NOTICE* "$dir"/PATENTS*; do
			[ -f "$file" ] || continue
			case $file in *.go) continue ;; esac
			to=$out/$module${dir#"$root"}
			# It is there already from another package of the module, and read-only as in Go's cache
			[ ! -e "$to/${file##*/}" ] || continue
			mkdir -p "$to"
			cp "$file" "$to/"
		done
		[ "$dir" != "$root" ] || break
		dir=${dir%/*}
	done
done <"$list"

cut -f1 "$list" | sort -u | while read -r module; do
	[ -n "$(find "$out/$module" -type f 2>/dev/null | head -n 1)" ] || {
		echo "no license found in $module" >&2
		exit 1
	}
done
chmod -R u=rwX,go=rX "$out"
