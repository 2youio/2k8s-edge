#!/bin/sh
# The client's tests read a kubeconfig only, and all skip themselves without one: here it is that of the pod.
set -eu
account=/var/run/secrets/kubernetes.io/serviceaccount
export KUBECONFIG=/tmp/kubeconfig
cat >$KUBECONFIG <<END
apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "https://kubernetes.default.svc", certificate-authority: $account/ca.crt}}]
users: [{name: u, user: {token: $(cat $account/token)}}]
contexts: [{name: c, context: {cluster: c, user: u}}]
current-context: c
END
cd /src
set -- kubernetes/e2e_test kubernetes/aio/e2e_test
if [ -n "${ONLY:-}" ]; then
    set -- "$@" -k "$(sed 's/.* //; s/\[.*//' "$ONLY" | paste -s -d ' ' - | sed 's/ / or /g')"
fi
exec pytest -q --tb=short --junitxml="$RESULTS/junit.xml" "$@"
