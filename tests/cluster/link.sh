#!/bin/sh
# The way between the core and the edge of run.sh's clusters, and the hosts of their edge nodes. tests/apps calls it.
set -eu

usage() {
    echo "usage: tests/cluster/link.sh cut|restore
       tests/cluster/link.sh restart-services|restart-host <node>
       tests/cluster/link.sh load <node> <docker save's file>
       tests/cluster/link.sh crictl <node> <argument>..." >&2
    exit 2
}
name=${CLUSTER_NAME:-2k8s-edge-test}
# container <node> is its host: that of edge-1 has no number.
container() {
    case $1 in
    edge-1) echo "$name-edge" ;;
    edge-[23]) echo "$name-$1" ;;
    *)
        echo "$1 is no edge node of run.sh" >&2
        exit 1
        ;;
    esac
}
paused() { [ "$(docker inspect -f '{{.State.Paused}}' "$name-gateway")" = true ]; }
tunnel_down() { docker exec "$1" curl -sk -m 5 "https://127.0.0.1:10550/healthz?verbose" | grep -q 'tunnel down'; }

case ${1:-} in
cut)
    paused || docker pause "$name-gateway" >/dev/null # what is sent vanishes, as on a broken link
    for host in $(docker ps --format '{{.Names}}' | grep -xE "$name-edge(-[23])?"); do
        docker exec "$host" systemctl is-enabled -q 2k8s-kube-api.service 2>/dev/null || continue # no edge node
        i=0
        until tunnel_down "$host"; do # the ping's interval and its timeout are 90 s
            i=$((i + 1))
            [ $i -lt 60 ] || {
                echo "$host has not noticed that the link is cut" >&2
                exit 1
            }
            sleep 2
        done
    done
    ;;
restore) ! paused || docker unpause "$name-gateway" >/dev/null ;;
restart-services)
    [ $# -eq 2 ] || usage
    host=$(container "$2")
    docker exec "$host" systemctl restart 2k8s-kube-api.service kubelet.service
    ;;
restart-host)
    [ $# -eq 2 ] || usage
    host=$(container "$2")
    docker restart "$host" >/dev/null
    sleep 10 # for cgroup.service, which fails while a "docker exec" runs
    ;;
load)
    [ $# -eq 3 ] || usage
    case $2 in
    "$name"-control-plane) host=$2 ;; # for what runs once more on a core node
    *) host=$(container "$2") ;;
    esac
    docker exec -i "$host" ctr -n k8s.io images import - <"$3" >/dev/null
    ;;
crictl)
    [ $# -gt 2 ] || usage
    host=$(container "$2")
    shift 2
    exec docker exec "$host" crictl "$@"
    ;;
*) usage ;;
esac
