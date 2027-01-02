#!/bin/sh
# state.sh <way> <namespace>...: pods, events and logs of an app that has failed, before it is removed, to /results/state-<way>.log.
set -u
exec >"/results/state-$1.log" 2>&1
shift
k() { kubectl -n "$ns" --request-timeout 10s "$@"; }
for ns; do
    printf "\n=== %s\n" "$ns"
    k get all,pvc -o wide
    k get events --sort-by .lastTimestamp | tail -60
    k get pods -o json | jq -r '.items[] | .metadata.name as $pod | (.spec.initContainers // [], .spec.containers)[] | "\($pod) \(.name)"' |
        while read -r pod container; do
            printf '\n== %s %s, the container before\n' "$pod" "$container"
            k logs "$pod" -c "$container" --previous --tail 60 2>/dev/null
            printf '\n== %s %s\n' "$pod" "$container"
            k logs "$pod" -c "$container" --tail 150
        done
done
exit 0
