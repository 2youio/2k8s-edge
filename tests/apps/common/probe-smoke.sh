#!/bin/sh
# In the client pod, with the program of its node. /store has a line for each ConfigMap that the informer knows: name=value.
set -eu
url=http://probe.$NS:8080
case $1 in
ping) curl -fsS -m 4 -o /dev/null "$url/ping" ;; # the informer is in sync
write) curl -fsS -m 10 -d "$2" "$url/write" ;;   # makes the ConfigMap "value"
check)
    i=0
    until curl -fsS -m 4 "$url/store" | grep -qxF "value=$2"; do
        i=$((i + 1))
        [ $i -lt 10 ] || exit 1
        sleep 1
    done
    ;;
offline) [ "$(curl -fsS -m 4 "$url/leader")" = no ] ;;
esac
