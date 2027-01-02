#!/bin/sh
# maven.sh <module> <tests> <argument>...: runs these tests, or all, of a module that is built already, or those of ONLY.
set -eu
cd "$1"
tests=$2
shift 2
if [ -n "${ONLY:-}" ]; then
    # "<class> <method>(<types>)[<n>]"
    tests=$(sed 's/[({[].*//; s/ /#/' "$ONLY" | sort -u | paste -s -d , -)
fi
if [ -n "${SKIP:-}" ]; then # "<class>#<method>|..."
    tests="${tests:+$tests,}!$(echo "$SKIP" | sed 's/|/,!/g')"
fi
code=0
mvn -B -ntp test -Dsurefire.failIfNoSpecifiedTests=false ${tests:+"-Dtest=$tests"} "$@" || code=$?
cp target/surefire-reports/TEST-*.xml "$RESULTS"
exit $code
