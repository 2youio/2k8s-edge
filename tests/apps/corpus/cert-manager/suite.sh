#!/bin/sh
# The project's e2e tests, built from its source. They install Vault themselves.
set -eu
src=/cache/cert-manager-$COMMIT
export CGO_ENABLED=0 GOMODCACHE=/cache/go-mod GOCACHE=/cache/go-build
if [ ! -x "$src/e2e.test" ]; then
    rm -rf "$src"
    git init -q "$src"
    cd "$src"
    git fetch -q --depth 1 "$REPO" "$COMMIT"
    git checkout -q FETCH_HEAD
    cd test/e2e
    go build -o "$src/ginkgo" github.com/onsi/ginkgo/v2/ginkgo
    go test -c -tags e2e_test -o "$src/e2e.tmp" .
    mv "$src/e2e.tmp" "$src/e2e.test"
fi
cd "$src"
set -- --procs 10
if [ -n "${ONLY:-}" ]; then
    set -- "$@" --focus "$(sed 's/ \[[^]]*\]$//; s/[][\\.*+?(){}^$|]/\\&/g' "$ONLY" | paste -s -d '|' -)"
fi
./ginkgo "$@" --timeout 80m --no-color --output-dir "$RESULTS" --junit-report junit.xml \
    --skip "$SKIP" \
    ./e2e.test -- --repo-root=/dev/null --kubernetes-config="$KUBECONFIG" --feature-gates=
