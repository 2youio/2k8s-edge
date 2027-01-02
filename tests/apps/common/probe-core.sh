#!/bin/sh
# meanwhile: changes what the informers know, while the link is cut. after: they know it, without a restart, and one of them leads.
# Without an argument, as the last step of an outage: another change, and the same.
set -eu
k() { kubectl -n "$NS" "$@"; }
set_value() { # <name> <value>
    k apply -f - <<END
apiVersion: v1
kind: ConfigMap
metadata: {name: $1, labels: {probe: "yes"}}
data: {value: "$2"}
END
}
ask() { k get --raw "/api/v1/namespaces/$NS/pods/$1:8080/proxy/$2"; }

good() {
    leaders=0
    for pod in $pods; do
        ask "$pod" store | sort >/tmp/pod || return 1
        cmp -s /tmp/core /tmp/pod || return 1
        [ "$(ask "$pod" leader)" != yes ] || leaders=$((leaders + 1))
    done
    [ $leaders -eq 1 ]
}

case ${1:-} in
meanwhile)
    set_value meanwhile 1
    k delete configmap gone
    exit
    ;;
after)
    restarts=$(k get pods -l app=probe -o jsonpath='{.items[*].status.containerStatuses[*].restartCount}')
    case $restarts in
    *[1-9]*)
        echo "a program has restarted in an outage in which nothing else did: $restarts" >&2
        exit 1
        ;;
    esac
    ;;
*)
    set_value meanwhile 2
    set_value later 1
    ;;
esac
k get configmap -l probe=yes -o json | jq -r '.items[] | .metadata.name + "=" + .data.value' | sort >/tmp/core
pods=$(k get pods -l app=probe -o jsonpath='{.items[*].metadata.name}')
i=0
until good; do
    i=$((i + 1))
    [ $i -lt 20 ] || {
        echo "leaders: $leaders; the core has" >&2
        cat /tmp/core >&2
        for pod in $pods; do
            echo "$pod has" >&2
            ask "$pod" store >&2 || :
        done
        exit 1
    }
    sleep 5
done
