#!/bin/sh
# Publishes a GitHub release for a tag that exists. It can be run again: it starts an unfinished
# release over, and only checks a published one, whose files are never replaced.
# Usage: hack/publish.sh <tag> <notes> <--latest|--latest=false|--prerelease> <file>...
set -eu

tag=$1 notes=$2 kind=$3
shift 3
state=$(gh release view "$tag" --json isDraft --jq .isDraft 2>&1) || true
case $state in
false)
	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	gh release download "$tag" --dir "$tmp"
	for file; do
		cmp "$file" "$tmp/${file##*/}"
	done
	echo "$tag is published already, with the same files"
	exit
	;;
true) gh release delete "$tag" --yes ;; # a draft; the tag stays
"release not found") ;;
*)
	echo "$state" >&2
	exit 1
	;;
esac
gh release create "$tag" --verify-tag "$kind" --title "$tag" --notes "$notes" "$@"
