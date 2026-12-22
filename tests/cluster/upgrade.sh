# shellcheck shell=sh disable=SC2154 # the variables are run.sh's
# Read by run.sh --with upgrade: gives edge-1 other settings, a new 2k8s-kube-api with new units, one whose
# unit does not work, one that does not start, and then host steps.

# shellcheck source=/dev/null
. "$here/releases.sh"

step "a release with a good version and two that do not work"
good=0.0.1-test
broken=0.0.2-test
bad_unit=0.0.3-test
printf '#!/bin/sh\nexit 1\n' >"$work/broken"
# with_units <version> <file> <unit> <line for its [Service]> [<unit> <line>] builds a 2k8s-kube-api
# whose release has other units.
with_units() {
    built=$1 to=$2
    shift 2
    replaced=
    while [ $# -gt 0 ]; do
        sed "s|^\[Service\]\$|&\n$2|" "deploy/node/$1" >"$work/$built-$1"
        replaced="$replaced${replaced:+,}\"$PWD/deploy/node/$1\":\"$work/$built-$1\""
        shift 2
    done
    echo "{\"Replace\":{$replaced}}" >"$work/overlay.json"
    CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -overlay "$work/overlay.json" -ldflags "-X main.version=$built" -o "$to" ./cmd/2k8s-kube-api
}
with_units "$good" "$work/good" kubelet.service Environment=UNIT_OF=good 2k8s-kube-api.service Environment=UNIT_OF=good
with_units "$bad_unit" "$work/bad-unit" 2k8s-kube-api.service EnvironmentFile=/no/such/file
add_release "v$good" "2k8s-kube-api-$good" "$work/good" >"$work/sums-good"
add_release "v$broken" "2k8s-kube-api-$broken" "$work/broken" >"$work/sums-broken"
add_release "v$bad_unit" "2k8s-kube-api-$bad_unit" "$work/bad-unit" >"$work/sums-bad-unit"
serve_releases "$edge"
kubectl -n 2k8s-edge create configmap edge-artifacts --from-file=good="$work/sums-good" --from-file=broken="$work/sums-broken" --from-file=bad-unit="$work/sums-bad-unit"
# A drain does not take pods that nobody would make again.
kubectl delete -f "$here/workload.yaml" -f "$here/from-core.yaml"

step "settings of the cluster"
settings_of() { node '.metadata.annotations.edge\.2you\.io/settings'; }
software() { node '.status.conditions[?(@.type=="EdgeSoftwareCurrent")].message'; }
# set_nodes <key> <value> gives all nodes a setting.
set_nodes() {
    settings=$(settings_of)
    kubectl -n 2k8s-edge patch configmap node-settings --type merge -p "{\"data\":{\"$1\":\"$2\"}}"
}
# has_new <line of node.env>: edge-1 has other settings than before, and works with them.
has_new() {
    now=$(settings_of) && [ -n "$now" ] && [ "$now" != "$settings" ] &&
        on_edge grep -qxF "$1" /opt/2k8s-edge/etc/node.env
}
says() { software | grep -F "$1"; }
wait_for 60 kubectl wait --for=condition=EdgeConnected node/edge-1 --timeout=5s
containers >"$work/before"
[ -s "$work/before" ] || fail "edge-1 has no containers"
pid_of_api() { on_edge systemctl show -p MainPID --value 2k8s-kube-api.service; }
set_nodes releases-url "$releases_url"
wait_for 360 has_new "RELEASES_URL=$releases_url"

pid=$(pid_of_api)
set_nodes hub-url "wss://$gateway:1/tunnel"
wait_for 120 says "no hub at wss://$gateway:1/tunnel"
set_nodes hub-url "wss://$gateway:10443" # without the path
wait_for 120 says "it answers 404"
on_edge grep -qxF "HUB_URL=wss://$gateway:10443/tunnel" /opt/2k8s-edge/etc/node.env || fail "edge-1 has the address of no hub"
[ "$(pid_of_api)" = "$pid" ] || fail "2k8s-kube-api was started again for the address of no hub"

# Another name of the hubs, first beside the old one, as deploy/node/README.md has it.
address=$(on_edge getent hosts "$gateway") || fail "edge-1 does not know $gateway"
address=$(echo "$address" | awk 'NR == 1 {print $1}')
docker exec "$edge" sh -c "echo '$address new-$gateway' >>/etc/hosts"
kubectl -n 2k8s-edge patch configmap 2k8s-hub-settings --type merge -p "{\"data\":{\"tunnel-names\":\"$gateway,new-$gateway\"}}"
kubectl -n 2k8s-edge rollout restart daemonset/2k8s-hub
kubectl -n 2k8s-edge rollout status daemonset/2k8s-hub --timeout=180s
set_nodes hub-url "wss://new-$gateway:10443/tunnel"
wait_for 360 has_new "HUB_URL=wss://new-$gateway:10443/tunnel"
wait_for 120 kubectl wait --for=condition=EdgeSoftwareCurrent node/edge-1 --timeout=5s
is_well

kubelet_version=$(node .status.nodeInfo.kubeletVersion)
# upgrade <build> <2k8s-kube-api version>
upgrade() {
    kubectl apply -f - <<END
apiVersion: edge.2you.io/v1alpha1
kind: EdgeNodeUpgrade
metadata: {name: $1}
spec:
  build: $1
  versions: {kubelet: $kubelet_version, kubeApi: $2}
  nodes: [edge-1]
  drainTimeout: 3m
  nodeTimeout: 10m # more than the rollback takes
END
}
runs_good() { on_edge /opt/2k8s-edge/bin/2k8s-kube-api version | grep -qxF "$good"; }
# same_containers: the node is well, on the good version, with the containers of before.
same_containers() {
    runs_good || fail "edge-1 does not run 2k8s-kube-api $good"
    is_well
    wait_for 120 kubectl wait --for=condition=EdgeConnected node/edge-1 --timeout=5s
    sleep 40 # as long as keeps_containers
    containers >"$work/after"
    diff "$work/before" "$work/after" || fail "the containers have changed"
}

step "a new version"
upgrade good "$good"
completes good Succeeded
same_containers

# has_units: the running processes were started with the units of the good version.
# shellcheck disable=SC2016 # for the shell of the host
has_units() {
    on_edge sh -c 'for u in kubelet 2k8s-kube-api; do
        tr "\0" "\n" <"/proc/$(systemctl show -p MainPID --value $u.service)/environ" | grep -qx UNIT_OF=good || exit 1
    done'
}
has_units || fail "edge-1 has not the units of 2k8s-kube-api $good"
on_edge test -x /opt/2k8s-edge/share/join.sh || fail "edge-1 has no join.sh"

step "a version whose unit does not work"
upgrade bad-unit "$bad_unit"
completes bad-unit NodesFailed
echo "it failed: $(failure_of bad-unit)"
case $(failure_of bad-unit) in *RolledBack*"units of its release"*) ;; *) fail "bad-unit failed for another reason" ;; esac
same_containers
has_units || fail "edge-1 has not gone back to the units of $good"

step "a version that does not start"
upgrade broken "$broken"
completes broken NodesFailed
echo "it failed: $(failure_of broken)"
case $(failure_of broken) in *RolledBack*) ;; *) fail "broken failed for another reason" ;; esac
same_containers

kubectl apply -f dist/2k8s-edge-host-step.yaml
# host_step <revision> <script, one line> makes the PodTemplate.
host_step() {
    kubectl apply -f - <<END
apiVersion: v1
kind: PodTemplate
metadata: {name: host-step, namespace: 2k8s-edge-host, labels: {edge.2you.io/host-step: "$1"}}
template:
  spec:
    restartPolicy: Never
    automountServiceAccountToken: false
    nodeSelector: {capability.2you.io/edge-agent: 2k8s-edge}
    containers:
      - name: step
        image: quay.io/curl/curl:8.24.0 # it is there already
        command:
          - sh
          - -c
          - |-
            $2
        terminationMessagePolicy: FallbackToLogsOnError
        securityContext: {privileged: true, runAsUser: 0}
        env:
          - {name: REVISION, valueFrom: {fieldRef: {fieldPath: "metadata.annotations['edge.2you.io/host-step']"}}}
          - {name: DEADLINE, valueFrom: {fieldRef: {fieldPath: "metadata.annotations['edge.2you.io/deadline']"}}}
        volumeMounts: [{name: run, mountPath: /host}]
    volumes: [{name: run, hostPath: {path: /run}}]
END
}
# step_upgrade <name> <build> <2k8s-kube-api version> <revision> <without a drain: true|false>
step_upgrade() {
    kubectl apply -f - <<END
apiVersion: edge.2you.io/v1alpha1
kind: EdgeNodeUpgrade
metadata: {name: $1}
spec:
  build: $2
  versions: {kubelet: $kubelet_version, kubeApi: $3}
  nodes: [edge-1]
  drainTimeout: 3m
  nodeTimeout: 5m
  hostStep: {revision: "$4", withoutDrain: $5}
END
}
had_step() { [ "$(node '.metadata.labels.edge\.2you\.io\.node-restriction\.kubernetes\.io/host-step')" = "$1" ]; }
step_runs() { on_edge cat /run/host-step-test; }

step "a host step alone"
# shellcheck disable=SC2016 # for the shell of the step
host_step r1 'echo "$REVISION" >>/host/host-step-test && [ "$DEADLINE" -gt "$(date +%s)" ]'
containers >"$work/before"
step_upgrade step-1 good "$good" r1 true
completes step-1 Succeeded
had_step r1 || fail "edge-1 has no label of the step"
[ "$(step_runs)" = r1 ] || fail "the step has run otherwise: $(step_runs)"
same_containers

step "what 2k8s-hub may run as a host step"
as_hub=--as=system:serviceaccount:2k8s-edge:2k8s-hub
job=$(kubectl -n 2k8s-edge-host get jobs -o 'jsonpath={.items[0].metadata.name}')
# changed <jq program> has the apiserver judge the hub's Job with a change, as if the hub made it.
changed() {
    kubectl -n 2k8s-edge-host get job "$job" -o json | jq "{apiVersion, kind, metadata: {name: \"x\", namespace: .metadata.namespace}, spec} |
        del(.spec.selector, .spec.template.metadata.labels[\"controller-uid\", \"job-name\", \"batch.kubernetes.io/controller-uid\", \"batch.kubernetes.io/job-name\"]) | $1" |
        kubectl create --dry-run=server "$as_hub" -f - 2>&1
}
changed . || fail "the hub's own Job is refused"
for change in '.spec.template.spec.containers[0].image = "x"' '.spec.template.spec.hostPID = true' '.spec.completionMode = "Indexed"'; do
    if refused=$(changed "$change"); then fail "2k8s-hub may have $change"; fi
    case $refused in *2k8s-hub-host-steps*) ;; *) fail "$change is refused for another reason: $refused" ;; esac
done
if kubectl -n 2k8s-edge-host create configmap x --dry-run=server "$as_hub"; then fail "2k8s-hub may create ConfigMaps for the host step"; fi
kubectl annotate node edge-1 test=x --dry-run=server "$as_hub" || fail "the policies for the host step keep 2k8s-hub off Nodes"

step "the same step again"
step_upgrade step-2 good "$good" r1 true
completes step-2 Succeeded
[ "$(step_runs)" = r1 ] || fail "the step has run again: $(step_runs)"

step "a host step that fails"
host_step r2 'echo "no such table" && exit 3'
step_upgrade step-3 broken "$broken" r2 false
completes step-3 NodesFailed
echo "it failed: $(failure_of step-3)"
case $(failure_of step-3) in "host step: no such table") ;; *) fail "step-3 failed for another reason" ;; esac
had_step r1 || fail "edge-1 has the label of a step that has failed"
same_containers
echo "=== passed: upgrades of a node"
