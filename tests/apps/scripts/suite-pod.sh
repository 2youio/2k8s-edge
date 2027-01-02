#!/bin/sh
# Runs the app's suite in a pod on the first of NODES, with all rights, and fetches the results. The script is RUN, the image IMAGE.
# After a failure the pod stays, for state.sh.
set -eu
k() { kubectl -n "$NS" "$@"; }
gone() { k delete pod,configmap suite suite-common --ignore-not-found --wait >/dev/null; }
gone
k create serviceaccount suite --dry-run=client -o yaml | k apply -f - >/dev/null
k create clusterrolebinding "$NS-suite" --clusterrole cluster-admin --serviceaccount "$NS:suite" --dry-run=client -o yaml | k apply -f - >/dev/null
k create configmap suite --from-file=/app ${ONLY:+--from-file=only.txt="$ONLY"} >/dev/null
set --
[ ! -d /common ] || set -- --from-file=/common
k create configmap suite-common "$@" >/dev/null
jq -n --arg node "${NODES%% *}" --arg image "$IMAGE" --arg run "$RUN" --arg only "${ONLY:+/app/only.txt}" '{
    apiVersion: "v1", kind: "Pod", metadata: {name: "suite"},
    spec: {nodeName: $node, serviceAccountName: "suite", restartPolicy: "Never", terminationGracePeriodSeconds: 1,
        containers: [{name: "suite", image: $image, imagePullPolicy: "Never",
            command: ["sh", "-c", "mkdir -p /results; code=0; sh \"$0\" || code=$?; echo $code >/tmp/exit; exec sleep 2147483", $run],
            env: ({RESULTS: "/results", ONLY: $only} + (env | {NS, VERSION, REPO, COMMIT, NODES, SKIP}) | to_entries | map(select((.value // "") != "") | {name: .key, value})),
            volumeMounts: [{name: "app", mountPath: "/app"}, {name: "common", mountPath: "/common"}]}],
        volumes: [{name: "app", configMap: {name: "suite"}}, {name: "common", configMap: {name: "suite-common"}}]}}' | k apply -f - >/dev/null
k wait pod/suite --for condition=Ready --timeout 5m >/dev/null
k logs -f suite &
until code=$(k exec suite -- cat /tmp/exit 2>/dev/null); do
    phase=$(k get pod suite -o jsonpath='{.status.phase}') || phase=
    case $phase in
    Failed | Succeeded)
        echo "the pod of the suite has ended" >&2
        exit 1
        ;;
    esac
    sleep 5
done
k exec suite -- tar -C /results -cf - . | tar -C "$RESULTS" -xf -
[ "$code" != 0 ] || gone
exit "$code"
