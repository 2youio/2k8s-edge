#!/bin/sh
# install | uninstall: a server with a certificate. The webhook that checks the certificate takes a moment to work.
set -eu
[ "$1" = install ] || exit 0 # its namespace goes
n=0
until kubectl apply -n "$NS" -f /app/server.yaml; do
    n=$((n + 1))
    [ $n -lt 60 ] || exit 1
    sleep 5
done
kubectl wait -n "$NS" --for=condition=Ready --timeout=5m certificate/server
