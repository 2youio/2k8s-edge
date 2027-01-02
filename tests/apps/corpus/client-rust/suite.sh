#!/bin/sh
# The client's tests that need a cluster, built in the image: kube-rs marks them as ignored.
set -eu
cd /src
mkdir -p .config
printf '[profile.default]\nfail-fast = false\n[profile.default.junit]\npath = "junit.xml"\n' >.config/nextest.toml
if [ -n "${ONLY:-}" ]; then
    filter=$(sed 's/.* //; s/.*/test(=&)/' "$ONLY" | paste -s -d '|' -)
else
    filter="not test(/$SKIP/)"
fi
code=0
# One at a time: one cordons a node of its own and counts those that are open.
cargo-nextest nextest run --archive-file /tests.tar.zst --extract-to /tmp --extract-overwrite --workspace-remap /src \
    --run-ignored only --test-threads 1 --no-tests fail -E "$filter" || code=$?
cp /src/target/nextest/default/junit.xml "$RESULTS"
exit $code
