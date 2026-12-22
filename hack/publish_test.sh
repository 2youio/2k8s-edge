#!/bin/sh
# Tests publish.sh with a gh that keeps its release in a directory.
set -eu

publish=$(cd "$(dirname "$0")" && pwd)/publish.sh
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
mkdir bin files
echo a >files/a
echo b >files/b
cat >bin/gh <<'GH'
#!/bin/sh
echo "$2" >>calls
echo "$*" >last
case $2 in
view)
	[ ! -e down ] || { echo "HTTP 502" >&2; exit 1; }
	[ ! -e warn ] || echo "a warning" >&2
	[ -e release ] || { echo "release not found" >&2; exit 1; }
	if [ -e release/.draft ]; then echo true; else echo false; fi ;;
download) cp release/* "$5" ;;
delete) rm -r release ;;
create)
	mkdir release
	for f; do case $f in files/*) cp "$f" release/ ;; esac; done ;;
esac
GH
chmod +x bin/gh
PATH=$tmp/bin:$PATH

check() { # <what> <expected status> <expected calls>
	: >calls
	status=0
	"$publish" v1 notes --latest files/a files/b >out 2>&1 || status=1
	if [ "$status $(tr '\n' ' ' <calls)" != "$2 $3 " ]; then
		echo "$1: status $status, calls $(tr '\n' ' ' <calls)" >&2
		cat out >&2
		exit 1
	fi
}
check "new" 0 "view create"
[ "$(cat last)" = "release create v1 --verify-tag --latest --title v1 --notes notes files/a files/b" ] || { cat last >&2; exit 1; }
check "published" 0 "view download"
touch warn
check "an answer that is not clear" 1 "view"
rm warn
echo c >files/b
check "other bytes" 1 "view download"
rm release/b
check "a file is missing" 1 "view download"
touch release/.draft
check "unfinished" 0 "view delete create"
cmp files/b release/b
touch down
check "GitHub is down" 1 "view"
echo ok
