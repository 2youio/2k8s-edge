#!/bin/sh
# api.sh <configmap>: prints the HTTP status with which the pod's API answers for it.
set -eu
account=/var/run/secrets/kubernetes.io/serviceaccount
curl -sS -m 10 -o /dev/null -w '%{http_code}' --cacert $account/ca.crt -H "Authorization: Bearer $(cat $account/token)" \
    "https://kubernetes.default.svc/api/v1/namespaces/$(cat $account/namespace)/configmaps/$1"
