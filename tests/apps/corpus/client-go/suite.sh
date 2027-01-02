#!/bin/sh
# client-go's examples, each a test: those that end must do so well, the others must print what shows that they work.
set -u
report=$RESULTS/junit.xml
echo '<testsuite name="examples">' >"$report"
# example <name> <what it must print> <argument>...
example() {
    name=$1 want=$2
    shift 2
    [ -z "${ONLY:-}" ] || grep -qxF "$name" "$ONLY" || return 0
    echo "=== $name"
    code=0
    timeout 60 "/examples/$name" "$@" >"/tmp/$name" 2>&1 </dev/null || code=$?
    cat "/tmp/$name"
    problem=
    case $code in
    0 | 143) grep -q "$want" "/tmp/$name" || problem="it did not print: $want" ;; # 143: it goes on for ever
    *) problem="exit code $code" ;;
    esac
    echo "<testcase name=\"$name\">${problem:+<failure message=\"$problem\"/>}</testcase>" >>"$report"
}
example in-cluster-client-configuration 'There are [1-9][0-9]* pods in the cluster'
example out-of-cluster-client-configuration 'There are [1-9][0-9]* pods in the cluster' -kubeconfig=
example leader-election 'Successfully acquired lease' -lease-lock-name=example -lease-lock-namespace=default -id=1
# It sees the pods of the next one.
example workqueue 'Sync/Add/Update for Pod demo-deployment' -kubeconfig= &
sleep 5
example create-update-delete-deployment 'Deleted deployment' -kubeconfig=
wait
example dynamic-create-update-delete-deployment 'Deleted deployment' -kubeconfig=
echo '</testsuite>' >>"$report"
! grep -q '<failure' "$report"
