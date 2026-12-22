#!/bin/sh
# Installs this checkout on a new cluster in Docker, joins an edge node that the cluster cannot
# dial, and checks what a node must do. See README.md.
set -eu

cd "$(dirname "$0")/../.."
here=tests/cluster

usage() {
    echo "usage: $here/run.sh [--keep] kind|k3s <Kubernetes minor version, such as 1.37>" >&2
    echo "       $here/run.sh clean" >&2
    exit 2
}

keep=
if [ "${1:-}" = --keep ]; then
    keep=yes
    shift
fi
name=2k8s-edge-test
edge_net=$name-edge
edge=$name-edge
gateway=$name-gateway # the only way from the edge to the core
curl_image=docker.io/curlimages/curl:8.24.0
nginx_image=docker.io/library/nginx:1.29-alpine

clean() {
    docker rm -fv "$edge" "$gateway" "$name-k3s" >/dev/null 2>&1 || :
    if command -v kind >/dev/null; then
        kind delete cluster --name "$name" >/dev/null 2>&1 || :
    fi
    docker network rm "$edge_net" "$name-core" >/dev/null 2>&1 || :
}
if [ "$*" = clean ]; then
    clean
    exit
fi
[ $# -eq 2 ] || usage
distribution=$1

# Each minor version: the node image of kind, also used as the edge's host, and that of k3s.
case $2 in
1.37)
    node_image=kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5
    k3s_image=rancher/k3s:v1.37.4-k3s1@sha256:df13d70f3ae9f8b4fc60516ef6c78d6f7da7367e41016611ed9a7f2e9b804f9a
    ;;
1.36)
    node_image=kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed
    k3s_image=rancher/k3s:v1.36.8-k3s1@sha256:be6b5f16c4979560eb7a6450470bff646e84e7c1f00d6cfc473c6c0894b2a834
    ;;
1.35)
    node_image=kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0
    k3s_image=rancher/k3s:v1.35.12-k3s1@sha256:e3b28e9af06f7e25ca4a056d340ef52ca43d47f85b68455b723d72ef4e96a49a
    ;;
*) usage ;;
esac
case $distribution in
kind)
    core=$name-control-plane
    labels=topology.2you.io/site=site-1,topology.kubernetes.io/zone=site-1
    core_net=kind # it makes this one itself
    preset=kubeadm
    ;;
k3s)
    core=$name-k3s
    labels= # in no site, as in plain Kubernetes
    core_net=$name-core
    preset=k3s
    ;;
*) usage ;;
esac

logs=${LOGS:-$PWD/dist/cluster-logs}
work=$(mktemp -d)
KUBECONFIG=$work/kubeconfig
export KUBECONFIG
step='the start'

step() {
    step=$1
    echo "=== $(date -u +%H:%M:%S) $step"
}
fail() {
    echo "FAILED: $*" >&2
    exit 1
}

# wait_for <seconds> <command>... runs the command every 2 seconds until it succeeds.
wait_for() {
    end=$(($(date +%s) + $1))
    shift
    until "$@" >"$work/wait" 2>&1; do
        if [ "$(date +%s)" -ge "$end" ]; then
            cat "$work/wait" >&2
            fail "$*"
        fi
        sleep 2
    done
}

on_edge() { docker exec "$edge" "$@"; }

# save <name> <command>... keeps the command's output with the logs.
save() {
    file=$logs/$1.txt
    shift
    "$@" >"$file" 2>&1
}
cluster_state() {
    kubectl get nodes,pods,svc,endpointslices,csr,sites -A -o wide --show-labels
    kubectl describe nodes
    kubectl describe pods -A
    kubectl get events -A --sort-by=.lastTimestamp
}
collect() {
    mkdir -p "$logs"
    save cluster cluster_state
    save 2k8s-hub kubectl -n 2k8s-edge logs ds/2k8s-hub --all-containers --prefix --tail=-1
    save 2k8s-hub-previous kubectl -n 2k8s-edge logs ds/2k8s-hub --all-containers --prefix --previous
    if [ "$distribution" = kind ]; then
        save control-plane docker exec "$core" sh -c 'tail -n +1 /var/log/pods/kube-system_kube-*/*/*.log /var/log/pods/2k8s-edge_*/*/*.log'
        save core-nft docker exec "$core" nft list ruleset
    else
        save k3s docker logs "$core"
        # kubectl logs needs the hub here.
        save core-pods docker exec "$core" sh -c 'tail -n +1 /var/log/pods/*/*/*.log'
    fi
    save edge-journal on_edge journalctl --no-pager
    save edge-host on_edge sh -c 'ip addr; ip route; iptables-save; cat /etc/cni/net.d/*; crictl ps -a; systemctl --failed'
    save edge-pods on_edge sh -c 'tail -n +1 /var/log/pods/*/*/*.log'
    save gateway docker logs "$gateway"
}

finish() {
    status=$?
    trap - EXIT
    set +e
    [ -z "$forward" ] || kill "$forward" 2>/dev/null
    docker unpause "$gateway" >/dev/null 2>&1
    if [ "$status" -ne 0 ]; then
        collect
        echo "FAILED at: $step. Logs are in $logs" >&2
    fi
    if [ -n "$keep" ]; then
        cp "$KUBECONFIG" dist/kubeconfig
        echo "The cluster stays: KUBECONFIG=$PWD/dist/kubeconfig. Remove it with $here/run.sh clean"
    else
        clean
    fi
    rm -rf "$work"
    exit "$status"
}
forward=
trap finish EXIT
trap 'exit 130' INT TERM

step "build"
arch=$(docker version --format '{{.Server.Arch}}')
version=0.0.0-test
hack/build.sh $version
docker build --quiet --platform "linux/$arch" -t 2k8s-hub:test .
go run ./hack/manifests $version docker.io/library/2k8s-hub:test

step "a $distribution cluster"
clean
if [ "$distribution" = kind ]; then
    # Without kind's CNI, which stops when it cannot make a route to a node's InternalIP. The one
    # core node gets the config that it would have written.
    printf '%s\n' 'kind: Cluster' 'apiVersion: kind.x-k8s.io/v1alpha4' 'networking: {disableDefaultCNI: true}' |
        kind create cluster --name "$name" --image "$node_image" --config -
    kind load docker-image --name "$name" 2k8s-hub:test
    cidr=
    has_cidr() {
        cidr=$(kubectl get node "$core" -o 'jsonpath={.spec.podCIDR}')
        [ -n "$cidr" ]
    }
    wait_for 60 has_cidr
    docker exec -i "$core" sh -c 'cat >/etc/cni/net.d/10-test.conflist' <<END
{"cniVersion": "0.4.0", "name": "test", "plugins": [
  {"type": "ptp", "ipMasq": true, "ipam": {"type": "host-local", "ranges": [[{"subnet": "$cidr"}]], "routes": [{"dst": "0.0.0.0/0"}]}},
  {"type": "portmap", "capabilities": {"portMappings": true}}]}
END
    wait_for 180 kubectl wait --for=condition=Ready "node/$core" --timeout=5s
else
    docker network create "$core_net" >/dev/null
    # As docs/install.md has it for k3s.
    conf=$work/etc/rancher/k3s
    mkdir -p "$conf/config.yaml.d"
    cp deploy/presets/k3s/egress-selector.yaml "$conf/2k8s-edge-egress-selector.yaml"
    cp deploy/presets/k3s/config.yaml "$conf/config.yaml.d/2k8s-edge.yaml"
    docker create --name "$core" --hostname core --network "$core_net" --privileged \
        --tmpfs /run --tmpfs /var/run -p 127.0.0.1::6443 \
        "$k3s_image" server --disable=traefik,servicelb,metrics-server --node-name=core --tls-san=127.0.0.1 >/dev/null
    docker cp -q "$work/etc/." "$core:/etc"
    docker start "$core" >/dev/null
    docker exec "$core" sh -c 'mkdir -p /var/lib/2k8s-hub && chown 65532:65532 /var/lib/2k8s-hub && chmod 700 /var/lib/2k8s-hub'
    wait_for 120 docker exec "$core" test -s /etc/rancher/k3s/k3s.yaml
    port=$(docker port "$core" 6443/tcp | sed -n '1s/.*://p')
    docker exec "$core" cat /etc/rancher/k3s/k3s.yaml | sed "s/127.0.0.1:6443/127.0.0.1:$port/" >"$KUBECONFIG"
    docker save 2k8s-hub:test | docker exec -i "$core" ctr -n k8s.io images import - >/dev/null
    wait_for 180 kubectl wait --for=condition=Ready node/core --timeout=5s
fi

step "install"
kubectl apply -f "dist/2k8s-edge-$preset.yaml"
kubectl -n 2k8s-edge create configmap 2k8s-hub-settings --from-literal=tunnel-names="$gateway"
# Runner disks are full and have swap; the edge's host is a container.
{
    cat deploy/node/kubelet-config.yaml
    printf '%s\n' 'failSwapOn: false' 'cgroupRoot: /kubelet' 'imageGCHighThresholdPercent: 100' \
        'evictionHard: {imagefs.available: "0%", nodefs.available: "0%", nodefs.inodesFree: "0%"}'
} >"$work/kubelet-config.yaml"
kubectl -n 2k8s-edge create configmap kubelet-config --from-file=kubelet="$work/kubelet-config.yaml" \
    --dry-run=client -o yaml | kubectl apply -f -
# The cluster's own DaemonSets stay off the edge.
for ds in $(kubectl -n kube-system get daemonsets -o name); do
    kubectl -n kube-system patch "$ds" --patch-file deploy/keep-off-edge.yaml
done
kubectl apply -f dist/2k8s-edge-daemonsets.yaml
kubectl -n 2k8s-edge rollout status daemonset/2k8s-hub --timeout=180s
wait_for 60 kubectl -n 2k8s-edge get configmap 2k8s-hub-ca
wait_for 90 kubectl -n kube-system get configmap 2k8s-kube-api-ca

kubectl apply -f - <<END
apiVersion: edge.2you.io/v1alpha1
kind: Site
metadata:
  name: site-1
spec: {}
END

step "a host that the core cannot reach"
docker network create "$edge_net" >/dev/null
printf 'events {}\nstream { server { listen 10443; proxy_pass %s:10443; } }\n' "$core" >"$work/nginx.conf"
docker create --name "$gateway" --network "$edge_net" "$nginx_image" >/dev/null
docker cp -q "$work/nginx.conf" "$gateway:/etc/nginx/nginx.conf"
docker network connect "$core_net" "$gateway"
docker start "$gateway" >/dev/null
docker run -d -t --name "$edge" --hostname edge-1 --network "$edge_net" --privileged \
    --security-opt seccomp=unconfined --security-opt apparmor=unconfined --cgroupns=private \
    --tmpfs /tmp --tmpfs /run --volume /var --volume /lib/modules:/lib/modules:ro "$node_image" >/dev/null
wait_for 60 on_edge systemctl is-active containerd
# kind prepares the kubelet's cgroup in its own unit of the kubelet. It works only while no
# "docker exec" runs, so not while join.sh waits.
on_edge sh -c 'rm -rf /etc/systemd/system/kubelet.service.d
printf "[Service]\nType=oneshot\nRemainAfterExit=yes\nRestart=on-failure\nRestartSec=1\nExecStart=/kind/bin/create-kubelet-cgroup-v2.sh\n" >/etc/systemd/system/cgroup.service
systemctl daemon-reload
systemctl start --no-block cgroup.service'
sleep 3
wait_for 60 on_edge systemctl is-active cgroup.service

step "join"
mkdir "$work/join"
cp deploy/node/* "$work/join/"
cp "$work/kubelet-config.yaml" "$work/join/"
cp "dist/2k8s-kube-api-$version-linux-$arch" "$work/join/2k8s-kube-api"
kubectl -n kube-system get configmap kube-root-ca.crt -o 'jsonpath={.data.ca\.crt}' >"$work/join/cluster-ca.crt"
kubectl -n kube-system get configmap extension-apiserver-authentication -o 'jsonpath={.data.client-ca-file}' >"$work/join/client-ca.crt"
kubectl -n 2k8s-edge get configmap 2k8s-hub-ca -o 'jsonpath={.data.ca\.crt}' >"$work/join/hub-ca.crt"
docker cp -q "$work/join" "$edge:/root/join"
random() { od -An -N"$1" -tx1 /dev/urandom | tr -d ' \n'; }
token_id=$(random 3)
token_secret=$(random 8)
in_an_hour=$(($(date +%s) + 3600))
expiration=$(date -u -d "@$in_an_hour" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -r "$in_an_hour" +%Y-%m-%dT%H:%M:%SZ)
kubectl apply -f - <<END
apiVersion: v1
kind: Secret
metadata:
  namespace: kube-system
  name: bootstrap-token-$token_id
type: bootstrap.kubernetes.io/token
stringData:
  token-id: $token_id
  token-secret: $token_secret
  usage-bootstrap-authentication: "true"
  auth-extra-groups: system:bootstrappers:2k8s-edge
  expiration: "$expiration"
END
echo "$token_id.$token_secret" | docker exec -i "$edge" sh /root/join/join.sh NODE_NAME=edge-1 \
    "HUB_URL=wss://$gateway:10443/tunnel" HUB_CA=/root/join/hub-ca.crt \
    CLUSTER_CA=/root/join/cluster-ca.crt CLIENT_CA=/root/join/client-ca.crt \
    KUBELET=/usr/bin/kubelet KUBE_API=/root/join/2k8s-kube-api TOKEN_FILE=- "NODE_LABELS=$labels"
wait_for 300 kubectl wait --for=condition=Ready node/edge-1 --timeout=5s
wait_for 60 kubectl wait --for=condition=EdgeConnected node/edge-1 --timeout=5s
for ds in cni-edge kube-proxy-edge coredns-edge; do
    kubectl -n kube-system rollout status "daemonset/$ds" --timeout=180s
done
kubectl get nodes -o wide

step "no other way between the core and the edge"
edge_ip=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$edge_net\").IPAddress}}" "$edge")
core_ip=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$core_net\").IPAddress}}" "$core")
on_edge curl -sk -o /dev/null "https://$edge_ip:10250/" || fail "the kubelet does not listen at $edge_ip"
if docker run --rm --network "$core_net" "$curl_image" -sk -m 5 -o /dev/null "https://$edge_ip:10250/"; then
    fail "the core's network reaches the kubelet at $edge_ip"
fi
if on_edge curl -sk -m 5 -o /dev/null "https://$core_ip:6443/"; then
    fail "the edge reaches the apiserver at $core_ip"
fi
if [ "$distribution" = kind ]; then
    virtual=$(kubectl get node edge-1 -o 'jsonpath={.metadata.labels.edge\.2you\.io\.node-restriction\.kubernetes\.io/virtual-ip}')
    [ -n "$virtual" ] || fail "edge-1 has no virtual address"
    internal_ip() { kubectl get node edge-1 -o 'jsonpath={.status.addresses[?(@.type=="InternalIP")].address}'; }
    has_virtual_ip() { [ "$(internal_ip)" = "$virtual" ]; }
    wait_for 120 has_virtual_ip
fi

step "pods, a Service, exec"
kubectl apply -f $here/workload.yaml
kubectl wait --for=condition=Ready pod -l app=test --timeout=180s
get_web() { kubectl exec client -- curl -fsS -m 5 http://web.default.svc.cluster.local/; }
wait_for 120 get_web
get_web | grep -q nginx || fail "the Service web answers something else"

step "logs -f"
kubectl logs -f --tail=1 ticker >"$work/ticker" &
five_ticks() { [ "$(grep -c '^tick' "$work/ticker")" -ge 5 ]; }
wait_for 30 five_ticks
kill $! 2>/dev/null || :

step "port-forward"
kubectl port-forward --address 127.0.0.1 pod/web :80 >"$work/forward" 2>&1 &
forward=$!
wait_for 30 grep -q '^Forwarding from' "$work/forward"
forward_port=$(sed -n 's/^Forwarding from 127.0.0.1:\([0-9]*\) .*/\1/p' "$work/forward")
curl -fsS -m 10 "http://127.0.0.1:$forward_port/" | grep -q nginx || fail "port-forward gives something else"
kill "$forward"
forward=

step "what 2k8s-hub says of the cluster"
for check in KubeletAccess NodeCertificates Authorization; do
    wait_for 180 kubectl -n 2k8s-edge wait --for="condition=edge.2you.io/$check" pod -l app.kubernetes.io/name=2k8s-hub --timeout=5s
done

step "reads during an outage"
kubectl create token reader --duration=2h | docker exec -i "$edge" sh -c 'umask 077; cat >/root/token'
kubectl -n 2k8s-edge get configmap 2k8s-kube-api-ca -o 'jsonpath={.data.ca\.crt}' | docker exec -i "$edge" sh -c 'cat >/root/api-ca.crt'
# read_config reads a ConfigMap at the node's API as the ServiceAccount reader.
read_config() {
    # shellcheck disable=SC2016 # expanded on the edge
    on_edge sh -c 'curl -fsS -m 20 --cacert /root/api-ca.crt -H "Authorization: Bearer $(cat /root/token)" \
        https://127.0.0.1:10550/api/v1/namespaces/default/configmaps/test' | grep -q '"greeting": *"hello"'
}
read_node() {
    on_edge curl -fsS -m 20 --cacert /root/api-ca.crt --cert /var/lib/kubelet/pki/kubelet-client-current.pem \
        https://127.0.0.1:10550/api/v1/nodes/edge-1 | grep -q '"name": *"edge-1"'
}
offline_web() {
    # shellcheck disable=SC2016 # expanded on the edge
    on_edge sh -c 'crictl exec "$(crictl ps -q --name "^client$")" curl -fsS -m 5 http://web.default.svc.cluster.local/' | grep -q nginx
}
wait_for 60 read_config
wait_for 60 read_node
docker pause "$gateway" >/dev/null # what is sent vanishes, as on a broken link
wait_for 180 read_config
wait_for 60 read_node
wait_for 60 offline_web
on_edge systemctl restart 2k8s-kube-api.service kubelet.service # from the disk
wait_for 120 read_config
wait_for 60 read_node
wait_for 60 offline_web

step "reconnect"
docker unpause "$gateway" >/dev/null
wait_for 180 get_web
wait_for 120 kubectl wait --for=condition=EdgeConnected node/edge-1 --timeout=5s
wait_for 180 kubectl wait --for=condition=Ready node/edge-1 --timeout=5s
restarts=$(kubectl get pods -l app=test -o 'jsonpath={.items[*].status.containerStatuses[*].restartCount}')
[ "$restarts" = "0 0 0" ] || fail "the outage restarted pods: $restarts"

if [ -n "$keep" ]; then
    echo "=== passed, without the removal: $distribution $2"
    exit
fi

step "removal"
kubectl delete -f $here/workload.yaml --wait=false
on_edge sh /root/join/join.sh reset
kubectl delete node edge-1
kubectl delete --ignore-not-found -f dist/2k8s-edge-daemonsets.yaml --wait=false
kubectl delete --ignore-not-found -f "dist/2k8s-edge-$preset.yaml" --timeout=180s
if [ "$distribution" = kind ] && docker exec "$core" nft list table ip edge-hub; then
    fail "the redirect stays on the host"
fi
if on_edge ip link show type dummy | grep -E 'dummy-(2k8s-edge|edge-dns)'; then
    fail "addresses stay on the edge's host"
fi
echo "=== passed: $distribution $2"
