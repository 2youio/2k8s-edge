#!/bin/sh
# ping | write <value> | check <value>, in the client pod. /store keeps a text in a file with the name of its SHA-1.
set -eu
url=http://podinfo.$NS:9898
case $1 in
ping) curl -fsS -m 4 -o /dev/null "$url/healthz" ;;
write) curl -fsS -m 10 -d "$2" "$url/store" ;;
check) [ "$(curl -fsS -m 10 "$url/store/$(printf %s "$2" | sha1sum | cut -d ' ' -f 1)")" = "$2" ] ;;
esac
