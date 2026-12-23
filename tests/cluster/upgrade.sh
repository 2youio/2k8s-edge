# shellcheck shell=sh disable=SC2154 # the variables are run.sh's
# Read by run.sh --with upgrade: gives edge-1 other settings, a new 2k8s-kube-api with new units, another config of
# the kubelet, another kubelet, a version whose unit does not work, one that does not start, then host steps, and
# last the version of before.

# shellcheck source=/dev/null
. "$here/releases.sh"

step "releases: a good version, two that do not work, and the one that is there"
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
add_release "v$version" "2k8s-kube-api-$version" "dist/2k8s-kube-api-$version-linux-$arch" >"$work/sums-old"
kubelet_version=$(node .status.nodeInfo.kubeletVersion)
# The kubelet is there already, from the join: this one is not downloaded.
docker cp -q "$edge:/usr/bin/kubelet" "$work/kubelet"
add_release "kubelet-$kubelet_version" "kubelet-$kubelet_version" "$work/kubelet" >"$work/sum-kubelet"
cp "$work/sums-good" "$work/sums-kubelet"
for build in good broken bad-unit old; do cat "$work/sum-kubelet" >>"$work/sums-$build"; done
new_kubelet=v1.37.4
[ "$new_kubelet" != "$kubelet_version" ] || fail "edge-1 has the kubelet $new_kubelet already"
case $arch in
amd64) new_kubelet_sum=a5ff029af81e589483737d40bf1e1a755bdee0cc84eebddcb270999cfbe209cf ;;
arm64) new_kubelet_sum=de1384450c1fb83199883eedfbd747d7722c88d3ba6ea78251cdb606bc1b4fbc ;;
*) fail "no kubelet for $arch" ;;
esac
fetch "https://dl.k8s.io/release/$new_kubelet/bin/linux/$arch/kubelet" "$new_kubelet_sum" "$work/new-kubelet"
add_release "kubelet-$new_kubelet" "kubelet-$new_kubelet" "$work/new-kubelet" >>"$work/sums-kubelet"
serve_releases "$edge"
kubectl -n 2k8s-edge create configmap edge-artifacts --from-file=good="$work/sums-good" --from-file=broken="$work/sums-broken" \
    --from-file=bad-unit="$work/sums-bad-unit" --from-file=old="$work/sums-old" --from-file=kubelet="$work/sums-kubelet"
# A drain does not take pods that nobody would make again.
kubectl delete -f "$here/workload.yaml" -f "$here/from-core.yaml"

step "settings of the cluster"
settings_of() { node '.metadata.annotations.edge\.2you\.io/settings'; }
software() { node ".status.conditions[?(@.type==\"EdgeSoftwareCurrent\")].$1"; }
is_current() { [ "$(software status)" = True ]; }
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
says() { software message | grep -F "$1"; }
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
wait_for 120 is_current
is_well

# upgrade <exit code> <build> <2k8s-kube-api version> <option>...
upgrade() {
    code=$1 build=$2 kube_api=$3
    shift 3
    ends_with "$code" sh deploy/scripts/upgrade-node.sh --node edge-1 --build "$build" --kubelet "$kubelet_version" --kube-api "$kube_api" \
        --drain-timeout 3m --node-timeout 10m --settle 5s "$@" # 10m: more than the rollback takes
    [ "$code" != 0 ] || has_build "$build" || fail "edge-1 has not the label of build $build"
}
has_build() { [ "$(node '.metadata.labels.2you\.io/version')" = "$1" ]; }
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
upgrade 2 good "$bad_unit" # no version of this build
upgrade 0 good "$good" --drain --id one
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

step "a config of the kubelet that does not work, and another"
# set_config <maxPods> gives all nodes the config with this.
set_config() {
    { cat "$work/kubelet-config.yaml" && echo "maxPods: $1"; } >"$work/other-config.yaml"
    kubectl -n 2k8s-edge create configmap kubelet-config --from-file=kubelet="$work/other-config.yaml" --dry-run=client -o yaml | kubectl apply -f -
}
takes_pods() { [ "$(node .status.capacity.pods)" = "$1" ]; }
pods=$(node .status.capacity.pods)
set_config -5
gave_config_up() { [ "$(software reason)" = ConfigRolledBack ]; }
wait_for 600 gave_config_up
takes_pods "$pods" || fail "edge-1 has not the config of before"
same_containers
set_config 99
wait_for 360 takes_pods 99
wait_for 120 is_current

step "another kubelet, and the one of before"
runs_kubelet() { [ "$(node .status.nodeInfo.kubeletVersion)" = "$1" ]; }
upgrade 0 kubelet "$good" --drain --kubelet "$new_kubelet"
runs_kubelet "$new_kubelet" || fail "edge-1 does not run the kubelet $new_kubelet"
takes_pods 99 || fail "the new kubelet has another config"
upgrade 0 good "$good" --drain
runs_kubelet "$kubelet_version" || fail "edge-1 does not run the kubelet $kubelet_version"
same_containers

step "a version whose unit does not work"
upgrade 3 bad-unit "$bad_unit" --drain
because '*RolledBack*units of its release*'
has_build good || fail "edge-1 has the label of a build that has failed"
same_containers
has_units || fail "edge-1 has not gone back to the units of $good"

step "a version that does not start"
upgrade 3 broken "$broken" --drain
because '*RolledBack*'
same_containers

kubectl create namespace 2k8s-edge-host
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
had_step() { [ "$(node '.metadata.labels.edge\.2you\.io\.node-restriction\.kubernetes\.io/host-step')" = "$1" ]; }
step_runs() { on_edge cat /run/host-step-test; }

step "a host step alone"
# shellcheck disable=SC2016 # for the shell of the step
host_step r1 'echo "$REVISION" >>/host/host-step-test && [ "$DEADLINE" -gt "$(date +%s)" ]'
containers >"$work/before"
upgrade 0 good "$good" --host-step r1
had_step r1 || fail "edge-1 has no label of the step"
[ "$(step_runs)" = r1 ] || fail "the step has run otherwise: $(step_runs)"
same_containers

step "the same step again"
upgrade 0 good "$good" --host-step r1
[ "$(step_runs)" = r1 ] || fail "the step has run again: $(step_runs)"

step "a host step that fails"
host_step r2 'echo "no such table" && exit 3'
upgrade 0 good "$good" --host-step r1 # the node has had it, whatever the PodTemplate is now
upgrade 2 good "$good" --host-step r3
because '*is of revision r2, not r3*'
upgrade 3 broken "$broken" --drain --host-step r2
because 'host step: no such table'
had_step r1 || fail "edge-1 has the label of a step that has failed"
same_containers

step "a run that is killed, and the next one"
kubectl apply -f - <<END
apiVersion: apps/v1
kind: DaemonSet
metadata: {name: agent}
spec:
  selector: {matchLabels: {app: agent}}
  template:
    metadata: {labels: {app: agent}}
    spec:
      nodeSelector: {capability.2you.io/edge-agent: 2k8s-edge}
      tolerations: [{key: node-role.kubernetes.io/edge, operator: Exists}]
      terminationGracePeriodSeconds: 1
      containers: [{name: agent, image: "$curl_image", command: [sleep, "86400"]}]
END
kubectl rollout status daemonset/agent --timeout=180s
agent() { kubectl get pods -l app=agent -o 'jsonpath={.items[*].metadata.uid}'; }
agent_was=$(agent)
taint=edge.2you.io/maintenance
has_taint() { [ -n "$(node ".spec.taints[?(@.key==\"$taint\")].effect")" ]; }
sh deploy/scripts/upgrade-node.sh --node edge-1 --build old --kubelet "$kubelet_version" --kube-api "$version" \
    --drain --evict-daemonsets "$taint" --id last >/dev/null &
running=$!
wait_for 120 has_taint
kill -9 "$running" || fail "it has ended before it was killed"
wait "$running" || :
! uncordoned || fail "edge-1 is not cordoned"
upgrade 0 old "$version" --drain --evict-daemonsets "$taint" --id last
on_edge /opt/2k8s-edge/bin/2k8s-kube-api version | grep -qxF "$version" || fail "edge-1 does not run 2k8s-kube-api $version"
is_well
! has_taint || fail "edge-1 has the taint still"
[ "$(agent)" != "$agent_was" ] || fail "the pod of the DaemonSet has not left"
kubectl rollout status daemonset/agent --timeout=10s
ends_with 0 sh deploy/scripts/upgrade-node.sh release --node edge-1 --id last
echo "=== passed: upgrades of a node"
