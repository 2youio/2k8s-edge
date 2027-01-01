#!/bin/sh
# helm test, with its results as JUnit. Its tests are pods with random names.
set -eu
code=0
helm test podinfo -n "$NS" --timeout 3m >/tmp/out 2>&1 || code=$?
cat /tmp/out
awk -v code=$code '
    BEGIN { print "<testsuite name=\"helm test\">" }
    /^TEST SUITE:/ { name = $3; sub(/-[a-z0-9]+$/, "", name) }
    /^Phase:/ && name ~ /-test$/ {
        printf "<testcase name=\"%s\">%s</testcase>\n", name, $2 == "Succeeded" ? "" : "<failure message=\"" $2 "\"/>"
        failed += $2 != "Succeeded"
    }
    END {
        if (code && !failed) print "<testcase name=\"helm test\"><failure message=\"exit code " code "\"/></testcase>"
        print "</testsuite>"
    }' /tmp/out >"$RESULTS/junit.xml"
exit $code
