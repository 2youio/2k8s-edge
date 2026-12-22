# shellcheck shell=sh disable=SC2154 # the variables are run.sh's
# Read by run.sh and hubs.sh: metrics-server from its release.

metrics_release=https://github.com/kubernetes-sigs/metrics-server/releases/download/v0.9.2/components.yaml
metrics_sum=2c8b89d78dadd8e0b73c8d00a684d5e5e067f622616ef0f6af9b0278638cf504

# metrics_server <JSON patch operation>... installs it on the core, with these changes to its Deployment.
metrics_server() {
    mkdir "$work/metrics-server"
    curl -fsSL --proto '=https' --retry 5 -o "$work/metrics-server/components.yaml" "$metrics_release"
    echo "$metrics_sum  $work/metrics-server/components.yaml" | sha256sum -c
    {
        printf '%s\n' 'resources: [components.yaml]' 'patches:' '  - target: {kind: Deployment, name: metrics-server}' '    patch: |-'
        printf '      - %s\n' '{op: add, path: /spec/template/spec/tolerations, value: [{key: node-role.kubernetes.io/control-plane, operator: Exists}]}' "$@"
    } >"$work/metrics-server/kustomization.yaml"
    kubectl apply -k "$work/metrics-server"
}

# tops <node> [<pod>]: there are metrics of them.
tops() {
    kubectl top node "$1" --no-headers | tee "$work/top" && grep -q '[1-9][0-9]*Mi' "$work/top" || return 1
    [ $# -eq 1 ] || { kubectl top pod "$2" --no-headers | tee "$work/top" && grep -q '[1-9][0-9]*Mi' "$work/top"; }
}

no_metrics_server() { kubectl delete -k "$work/metrics-server" --timeout=60s; }
