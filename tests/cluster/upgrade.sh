# shellcheck shell=sh disable=SC2154 # the variables are run.sh's
# Read by run.sh --with upgrade: gives edge-1 a new 2k8s-kube-api, and then one that does not start.

# shellcheck source=/dev/null
. "$here/releases.sh"

step "a release with a good and a broken version"
good=0.0.1-test
broken=0.0.2-test
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -ldflags "-X main.version=$good" -o "$work/good" ./cmd/2k8s-kube-api
printf '#!/bin/sh\nexit 1\n' >"$work/broken"
add_release "v$good" "2k8s-kube-api-$good" "$work/good" >"$work/sums-good"
add_release "v$broken" "2k8s-kube-api-$broken" "$work/broken" >"$work/sums-broken"
serve_releases "$edge"
kubectl -n 2k8s-edge create configmap edge-artifacts --from-file=good="$work/sums-good" --from-file=broken="$work/sums-broken"
# As docs/releases.md has it for a mirror.
docker exec -i "$edge" sh -c 'mkdir -p /etc/systemd/system/2k8s-kube-api.service.d && cat >/etc/systemd/system/2k8s-kube-api.service.d/mirror.conf' <<END
[Service]
ExecStart=
$(sed -n '/^ExecStart=/,/[^\\]$/p' deploy/node/2k8s-kube-api.service | sed "\$s|\$| --releases-url=$releases_url|")
END
on_edge systemctl daemon-reload
on_edge systemctl restart 2k8s-kube-api.service
# A drain does not take pods that nobody would make again.
kubectl delete -f "$here/workload.yaml"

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
wait_for 60 kubectl wait --for=condition=EdgeConnected node/edge-1 --timeout=5s
containers >"$work/before"
[ -s "$work/before" ] || fail "edge-1 has no containers"

step "a new version"
upgrade good "$good"
completes good Succeeded
same_containers

step "a version that does not start"
upgrade broken "$broken"
completes broken NodesFailed
echo "it failed: $(failure_of broken)"
case $(failure_of broken) in *RolledBack*) ;; *) fail "broken failed for another reason" ;; esac
same_containers
echo "=== passed: upgrades of a node"
