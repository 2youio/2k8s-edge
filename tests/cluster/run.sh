#!/bin/sh
# Installs this checkout on a new cluster in Docker, joins an edge node that the cluster cannot
# dial, and checks what a node must do. See README.md.
set -eu

cd "$(dirname "$0")/../.."
here=tests/cluster

usage() {
    echo "usage: $here/run.sh [--keep] [--sites] [--with calico|calico-ipam|conformance|containerd|hubs|kubeedge|outage|upgrade] kind|k3s|microk8s <Kubernetes minor version, such as 1.37>" >&2
    echo "       $here/run.sh clean" >&2
    exit 2
}

keep=
sites=
with=
while :; do
    case ${1:-} in
    --keep) keep=yes ;;
    --sites) sites=yes ;; # two more edge nodes
    --with) # another test, in a file of its own
        case ${2:-} in calico | calico-ipam | conformance | containerd | hubs | kubeedge | outage | upgrade) with=$2 ;; *) usage ;; esac
        shift
        ;;
    *) break ;;
    esac
    shift
done
name=${CLUSTER_NAME:-2k8s-edge-test} # a name of its own keeps two runs on one host apart
export CLUSTER_NAME="$name" # for link.sh
edge_net=$name-edge
edge=$name-edge
image=2k8s-hub:$name
gateway=$name-gateway # the only way from the edge to the core
kubelet_port=$(sed -n 's/^port: //p' deploy/node/kubelet-config.yaml)
curl_image=quay.io/curl/curl:8.24.0
nginx_image=docker.io/library/nginx:1.31-alpine

clean() {
    docker rm -fv "$edge" "$edge-2" "$edge-3" "$gateway" "$name-releases" "$name-k3s" >/dev/null 2>&1 || :
    if command -v kind >/dev/null; then
        kind delete cluster --name "$name" >/dev/null 2>&1 || :
    fi
    docker network rm "$edge_net" "$name-core" >/dev/null 2>&1 || :
}
# new_network <name> [<option>...]: with the MTU $DOCKER_MTU, for a host whose own is below Docker's 1500.
new_network() { docker network create ${DOCKER_MTU:+--opt "com.docker.network.driver.mtu=$DOCKER_MTU"} "$@" >/dev/null; }
if [ "$*" = clean ]; then
    clean
    exit
fi
[ $# -eq 2 ] || usage
distribution=$1
[ "$with" != conformance ] || [ "$keep $distribution" = "yes kind" ] || usage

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
1.34)
    node_image=kindest/node:v1.34.11@sha256:44e222ee2132dab25ff87301682f89eb82c7880ea3a1bf543bfe9708fd08d67d
    k3s_image=rancher/k3s:v1.34.13-k3s1@sha256:fb940fd33b04fe6894e5c09ca1d976e25a5eb378e2ee49144401d660dd1d306f
    ;;
1.32) # the newest that KubeEdge supports
    [ "$with $distribution" = "kubeedge kind" ] || usage
    node_image=kindest/node:v1.32.11@sha256:5fc52d52a7b9574015299724bd68f183702956aa4a2116ae75a63cb574b35af8
    ;;
*) usage ;;
esac
[ "$with" != kubeedge ] || [ "$2" = 1.32 ] || usage
[ "$with" != upgrade ] || [ "$2" = 1.37 ] || usage # it has a kubelet of that version
[ "$with" != hubs ] || [ "$distribution" = kind ] || usage
[ "$with" != containerd ] || [ "$distribution" = kind ] || usage
case $with in calico*) [ "$distribution" = kind ] || usage ;; esac # calico.yaml has its pods' range
[ -z "$with" ] || [ -z "$sites" ] || usage
# site_status <site> <number>: it has so many nodes, all with a tunnel.
site_status() { [ "$(kubectl get site "$1" -o 'jsonpath={.status.nodes} {.status.connectedTunnels}')" = "$2 $2" ]; }
# address <node> is its InternalIP.
address() { kubectl get node "$1" -o 'jsonpath={.status.addresses[?(@.type=="InternalIP")].address}'; }
pod_range() { kubectl get node "$1" -o 'jsonpath={.spec.podCIDR}'; }
# connect_pods <container> <node> <container> <node> does what a CNI that connects nodes does, also after a restart.
connect_pods() {
    route_to "$1" "$4"
    route_to "$3" "$2"
}
route_to() { # <container> <other node>
    # shellcheck disable=SC2016 # expanded on the host
    docker exec -i "$1" sh -c 'cat >"/etc/systemd/system/$1.service" && systemctl enable --quiet --now "$1.service"' sh "route-to-$2" <<END
[Service]
Type=oneshot
ExecStart=ip route replace $(pod_range "$2") via $(address "$2")
# The config of cni-edge masquerades what leaves the node. 0x4000 is what kube-proxy masquerades.
ExecStart=iptables -w -t nat -I POSTROUTING -d $(pod_range "$2") -m mark ! --mark 0x4000/0x4000 -j ACCEPT
[Install]
WantedBy=multi-user.target
END
}
# no_core_cidrs: kind's kube-controller-manager gives no podCIDRs from now on.
no_core_cidrs() {
    docker exec "$core" sh -c 'f=/etc/kubernetes/manifests/kube-controller-manager.yaml
        sed s/--allocate-node-cidrs=true/--allocate-node-cidrs=false/ $f >/tmp/manager.yaml && cat /tmp/manager.yaml >$f'
    wait_for 180 gives_no_cidrs
}
gives_no_cidrs() {
    kubectl -n kube-system get pods -l component=kube-controller-manager -o 'jsonpath={.items[*].spec.containers[0].command}' |
        grep -q -e --allocate-node-cidrs=false || return 1
    kubectl -n kube-system wait --for=condition=Ready pods -l component=kube-controller-manager --timeout=5s
}
# hub_argument <argument> is for 2k8s-hub.
hub_argument() {
    kubectl -n 2k8s-edge patch daemonset 2k8s-hub --type=json \
        -p '[{"op": "add", "path": "/spec/template/spec/containers/0/args/-", "value": "'"$1"'"}]'
}
site_labels() { echo "topology.2you.io/site=$1,topology.kubernetes.io/zone=$1"; }
case $distribution in
kind)
    core=$name-control-plane
    labels=$(site_labels site-1)
    cores=$core # the control plane's nodes
    [ "$with" != hubs ] || cores="$core ${core}2 ${core}3"
    core_net=${KIND_EXPERIMENTAL_DOCKER_NETWORK:-kind} # kind makes it if it is not there
    ;;
k3s)
    core=$name-k3s
    labels= # in no site, as in plain Kubernetes
    core_net=$name-core
    ;;
microk8s) # a snap, so not in Docker but on this host, which it changes for good
    [ "${GITHUB_ACTIONS:-}" = true ] || {
        echo "microk8s is installed on the host itself: only on a runner of GitHub Actions" >&2
        exit 2
    }
    core=
    labels=
    core_net=$name-core
    ;;
*) usage ;;
esac
[ -z "$sites" ] || labels=$(site_labels site-1)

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
# online <node>: the tunnel is up, and the core knows that the node is ready.
online() {
    wait_for 180 kubectl wait --for=condition=EdgeConnected "node/$1" --timeout=5s
    wait_for 180 kubectl wait --for=condition=Ready "node/$1" --timeout=5s
}
# ipam <network> Gateway|Subnet
ipam() { docker network inspect -f "{{(index .IPAM.Config 0).$2}}" "$1"; }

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
        save control-plane docker exec "$core" sh -c 'tail -n +1 /var/log/pods/kube-system_kube-*/*/*.log /var/log/pods/kubeedge_*/*/*.log'
        for host in $cores; do
            save "$host-hub" docker exec "$host" sh -c 'tail -n +1 /var/log/pods/2k8s-edge_*/*/*.log; nft list ruleset'
        done
    elif [ "$distribution" = microk8s ]; then
        save microk8s sudo journalctl --no-pager -u snap.microk8s.daemon-kubelite
        save core-pods sudo sh -c 'tail -n +1 /var/log/pods/2k8s-edge_*/*/*.log'
    else
        save k3s docker logs "$core"
        save core-pods docker exec "$core" sh -c 'tail -n +1 /var/log/pods/*/*/*.log'
    fi
    for host in "$edge" "$edge-2" "$edge-3"; do
        docker inspect "$host" >/dev/null 2>&1 || continue
        save "$host-journal" docker exec "$host" journalctl --no-pager --merge # after a restart it has another machine ID
        save "$host" docker exec "$host" sh -c 'ip addr; ip route; iptables-save; cat /etc/cni/net.d/*; crictl ps -a; systemctl --failed'
        save "$host-pods" docker exec "$host" sh -c 'tail -n +1 /var/log/pods/*/*/*.log'
    done
    save gateway docker logs "$gateway"
    collect_more
}
collect_more() { :; } # for the files of --with

finish() {
    status=$?
    trap - EXIT
    set +e
    [ -z "$forward" ] || kill "$forward" 2>/dev/null
    if [ "$status" -ne 0 ]; then
        mkdir -p "$logs"
        # The rules change once the outage is over.
        save "$edge-at-failure" on_edge sh -c 'iptables-save; crictl ps -a; crictl pods'
    fi
    docker unpause "$gateway" >/dev/null 2>&1
    if [ "$status" -ne 0 ]; then
        collect
        echo "FAILED at: $step. Logs are in $logs" >&2
    fi
    if [ -n "$keep" ]; then
        cp "$KUBECONFIG" dist/kubeconfig
        echo "The cluster stays: KUBECONFIG=$PWD/dist/kubeconfig. Remove it with CLUSTER_NAME=$name $here/run.sh clean"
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
docker build --quiet --platform "linux/$arch" -t "$image" .
go run ./hack/manifests $version "docker.io/library/$image"
[ -z "$sites" ] || hack/package.sh $version

step "a $distribution cluster"
clean
[ "$distribution" = kind ] || new_network "$core_net"
if [ "$distribution" = kind ]; then
    # Without kind's CNI, which stops when it cannot make a route to a node's InternalIP. The core
    # nodes get the config that it would have written.
    {
        printf '%s\n' 'kind: Cluster' 'apiVersion: kind.x-k8s.io/v1alpha4' 'networking: {disableDefaultCNI: true}' 'nodes:'
        for _ in $cores; do echo '  - role: control-plane'; done
    } | kind create cluster --name "$name" --image "$node_image" --config -
    kind load docker-image --name "$name" "$image"
    has_cidr() {
        cidr=$(pod_range "$host")
        [ -n "$cidr" ]
    }
    for host in $cores; do
        wait_for 60 has_cidr
        docker exec -i "$host" sh -c 'cat >/etc/cni/net.d/10-test.conflist' <<END
{"cniVersion": "0.4.0", "name": "test", "plugins": [
  {"type": "ptp", "ipMasq": true, "ipam": {"type": "host-local", "ranges": [[{"subnet": "$cidr"}]], "routes": [{"dst": "0.0.0.0/0"}]}},
  {"type": "portmap", "capabilities": {"portMappings": true}}]}
END
    done
    wait_for 180 kubectl wait --for=condition=Ready nodes --all --timeout=5s
elif [ "$distribution" = microk8s ]; then
    core=$(ipam "$core_net" Gateway) # this host
    sudo snap install microk8s --classic --channel="$2/stable"
    sudo microk8s status --wait-ready --timeout 300 >/dev/null
    # As docs/install.md has it for MicroK8s.
    sudo microk8s enable rbac
    api_args=/var/snap/microk8s/current/args/kube-apiserver
    for arg in --authorization-mode=RBAC,Node --enable-admission-plugins=NodeRestriction --enable-bootstrap-token-auth=true; do
        sudo sed -i "/^${arg%%=*}[= ]/d" $api_args
        echo "$arg" | sudo tee -a $api_args >/dev/null
    done
    sudo snap restart microk8s.daemon-kubelite
    sudo microk8s status --wait-ready --timeout 300 >/dev/null
    # shellcheck disable=SC2024 # the file is this user's
    sudo microk8s config >"$KUBECONFIG"
    docker save "$image" | sudo microk8s ctr image import - >/dev/null
    wait_for 180 kubectl wait --for=condition=Ready nodes --all --timeout=5s
else
    # As docs/install.md has it for k3s.
    conf=$work/etc/rancher/k3s
    mkdir -p "$conf/config.yaml.d"
    echo 'egress-selector-mode: disabled' >"$conf/config.yaml.d/2k8s-edge.yaml"
    docker create --name "$core" --hostname core --network "$core_net" --privileged \
        --tmpfs /run --tmpfs /var/run -p 127.0.0.1::6443 \
        "$k3s_image" server --disable=traefik,servicelb,metrics-server --node-name=core --tls-san=127.0.0.1 >/dev/null
    docker cp -q "$work/etc/." "$core:/etc"
    docker start "$core" >/dev/null
    wait_for 120 docker exec "$core" test -s /etc/rancher/k3s/k3s.yaml
    port=$(docker port "$core" 6443/tcp | sed -n '1s/.*://p')
    docker exec "$core" cat /etc/rancher/k3s/k3s.yaml | sed "s/127.0.0.1:6443/127.0.0.1:$port/" >"$KUBECONFIG"
    docker save "$image" | docker exec -i "$core" ctr -n k8s.io images import - >/dev/null
    wait_for 180 kubectl wait --for=condition=Ready node/core --timeout=5s
fi

step "install"
kubectl apply -f dist/2k8s-edge.yaml
if [ "$distribution" = microk8s ]; then # its kube-controller-manager gives no podCIDRs
    hub_argument --default-pod-cidr=10.200.0.0/16
fi
# The podCIDRs of all nodes; on MicroK8s those that the hub gives.
case $distribution in
kind) pod_ranges=10.244.0.0/16 ;;
k3s) pod_ranges=10.42.0.0/16 ;;
*) pod_ranges=10.200.0.0/16 ;;
esac
kubectl -n 2k8s-edge create configmap 2k8s-hub-settings --from-literal=tunnel-names="$gateway" --from-literal=pod-ranges=$pod_ranges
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
new_network "$edge_net"
edge_subnet=$(ipam "$edge_net" Subnet)
docker network rm "$edge_net" >/dev/null # a network takes addresses by choice only in a subnet by choice
new_network --subnet "$edge_subnet" "$edge_net"
{
    printf 'events {}\nstream {\n'
    for port in 10443 10000 10002; do # the hub's, and those of KubeEdge's cloudcore
        # In turn to each hub, and to the next where none answers, as a load balancer does.
        echo "upstream core-$port {"
        for host in ${cores:-$core}; do echo "server $host:$port;"; done
        echo "}"
        echo "server { listen $port; proxy_pass core-$port; proxy_connect_timeout 2s; }"
    done
    echo '}'
} >"$work/nginx.conf"
docker create --name "$gateway" --network "$edge_net" "$nginx_image" >/dev/null
docker cp -q "$work/nginx.conf" "$gateway:/etc/nginx/nginx.conf"
docker network connect "$core_net" "$gateway"
docker start "$gateway" >/dev/null
if [ "$distribution" = microk8s ]; then # Docker keeps the networks apart, but not this host from them
    # Not on lo: what is redirected to the hub keeps its source, this host's address in that network.
    sudo iptables -I OUTPUT -d "$edge_subnet" ! -o lo -j REJECT
    sudo iptables -I INPUT -s "$edge_subnet" ! -i lo -j REJECT
fi

# start_host <container> <hostname> starts a host for an edge node. kind prepares the kubelet's
# cgroup in its own unit of the kubelet. It works only while no "docker exec" runs, so it is tried
# again, and not while join.sh waits. Its address is fixed: Docker may swap those of hosts that restart at once.
start_host() {
    last_ip=$((${last_ip:-100} + 1))
    docker run -d -t --name "$1" --hostname "$2" --network "$edge_net" --ip "${edge_subnet%.*}.$last_ip" --privileged \
        --security-opt seccomp=unconfined --security-opt apparmor=unconfined --cgroupns=private \
        --tmpfs /tmp --tmpfs /run --volume /var --volume /lib/modules:/lib/modules:ro "$node_image" >/dev/null
    wait_for 60 docker exec "$1" systemctl is-active containerd
    docker exec -i "$1" sh -c 'cat >/etc/systemd/system/cgroup.service' <<END
[Unit]
Before=kubelet.service
StartLimitIntervalSec=0
[Service]
Type=oneshot
RemainAfterExit=yes
Restart=on-failure
RestartSec=1
ExecStart=/kind/bin/create-kubelet-cgroup-v2.sh
[Install]
WantedBy=multi-user.target
END
    docker exec "$1" sh -c 'rm -rf /etc/systemd/system/kubelet.service.d
mkdir -p /var/log/journal
systemctl restart systemd-journald
systemctl daemon-reload
systemctl enable --quiet cgroup.service
systemctl start --no-block cgroup.service'
    sleep 3
    wait_for 60 docker exec "$1" systemctl is-active cgroup.service
}
# join_files puts what a host needs to join into $work/join.
join_files() {
    mkdir "$work/join"
    cp deploy/node/* "$work/join/"
    cp "$work/kubelet-config.yaml" "$work/join/"
    cp "dist/2k8s-kube-api-$version-linux-$arch" "$work/join/2k8s-kube-api"
    kubectl -n kube-system get configmap kube-root-ca.crt -o 'jsonpath={.data.ca\.crt}' >"$work/join/cluster-ca.crt"
    kubectl -n kube-system get configmap extension-apiserver-authentication -o 'jsonpath={.data.client-ca-file}' >"$work/join/client-ca.crt"
    kubectl -n 2k8s-edge get configmap 2k8s-hub-ca -o 'jsonpath={.data.ca\.crt}' >"$work/join/hub-ca.crt"
}
random() { od -An -N"$1" -tx1 /dev/urandom | tr -d ' \n'; }
# new_token makes a bootstrap token for one node: $token.
new_token() {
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
  token-id: "$token_id"
  token-secret: "$token_secret"
  usage-bootstrap-authentication: "true"
  auth-extra-groups: system:bootstrappers:2k8s-edge
  expiration: "$expiration"
END
    token=$token_id.$token_secret
}

start_host "$edge" edge-1
if [ "$with" = kubeedge ]; then # it joins as a node of KubeEdge
    # shellcheck source=/dev/null
    . "$here/kubeedge.sh"
    exit
fi

step "join"
join_files

# join_node <container> <node> <labels> [package] joins the host with a token of its own; with the files of the
# deb if so told.
join_node() {
    docker cp -q "$work/join" "$1:/root/join"
    command='sh /root/join/join.sh KUBE_API=/root/join/2k8s-kube-api'
    if [ "${4:-}" = package ]; then
        docker cp -q "dist/2k8s-edge-node_${version}_linux_$arch.deb" "$1:/root/node.deb"
        docker exec "$1" dpkg --install --force-depends /root/node.deb # kind's image has containerd, but not as a package
        docker exec "$1" sh -c 'rm /root/join/*.sh /root/join/*.service /root/join/2k8s-kube-api'
        command='2k8s-edge-node join'
    fi
    new_token
    # shellcheck disable=SC2086 # a command and its arguments
    echo "$token" | docker exec -i "$1" $command NODE_NAME="$2" \
        "HUB_URL=wss://$gateway:10443/tunnel" HUB_CA=/root/join/hub-ca.crt \
        CLUSTER_CA=/root/join/cluster-ca.crt CLIENT_CA=/root/join/client-ca.crt \
        KUBELET=/usr/bin/kubelet KUBELET_CONFIG=/root/join/kubelet-config.yaml TOKEN_FILE=- "NODE_LABELS=$3"
    wait_for 300 kubectl wait --for=condition=Ready "node/$2" --timeout=5s
    wait_for 60 kubectl wait --for=condition=EdgeConnected "node/$2" --timeout=5s
}
add_edge2() {
    start_host "$edge-2" edge-2
    join_node "$edge-2" edge-2 "$labels"
}
join_node "$edge" edge-1 "$labels"
if [ "$with" = conformance ]; then # its tests take two nodes whose pods reach each other for granted
    add_edge2
    connect_pods "$edge" edge-1 "$edge-2" edge-2
fi
for ds in cni-edge kube-proxy-edge coredns-edge; do
    kubectl -n kube-system rollout status "daemonset/$ds" --timeout=180s
done
kubectl get nodes -o wide
if [ "$with" = conformance ]; then
    # kind mounts files over two of /sys, and then no pod with a user namespace of its own gets a /sys.
    for host in $cores "$edge" "$edge-2"; do
        # shellcheck disable=SC2016 # expanded on the host
        docker exec "$host" sh -c 'for f in name uuid; do while umount "/sys/devices/virtual/dmi/id/product_$f" 2>/dev/null; do :; done; done'
    done
    wait_for 180 kubectl -n 2k8s-edge wait --for=condition=edge.2you.io/PodAccess pod -l app.kubernetes.io/name=2k8s-hub --timeout=5s
    echo "=== ready for tests/conformance: $distribution $2"
    exit
fi
if [ "$with" = containerd ]; then
    # shellcheck source=tests/cluster/containerd.sh
    . "$here/containerd.sh"
    exit
fi

step "no other way between the core and the edge"
edge_ip=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$edge_net\").IPAddress}}" "$edge")
if [ "$distribution" = microk8s ]; then
    core_api=$(ipam "$edge_net" Gateway):16443 # this host, on which the kubelet's port leads to the hub
    ping -c 1 127.0.0.1 >/dev/null
    if ping -c 1 -W 5 "$edge_ip" >/dev/null 2>&1; then
        fail "the core's host reaches $edge_ip"
    fi
else
    core_api=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$core_net\").IPAddress}}" "$core"):6443
fi
on_edge curl -sk -o /dev/null "https://$edge_ip:$kubelet_port/" || fail "the kubelet does not listen at $edge_ip"
if docker run --rm --network "$core_net" "$curl_image" -sk -m 5 -o /dev/null "https://$edge_ip:$kubelet_port/"; then
    fail "the core's network reaches the kubelet at $edge_ip"
fi
if on_edge curl -sk -m 5 -o /dev/null "https://$core_api/"; then
    fail "the edge reaches the apiserver at $core_api"
fi
internal_ip=$(address edge-1)
[ "$internal_ip" = "$edge_ip" ] || fail "edge-1 has the InternalIP $internal_ip, not its own $edge_ip"

step "pods, a Service, exec"
kubectl apply -f $here/workload.yaml
kubectl wait --for=condition=Ready pod -l app=test --timeout=180s
get_web() { kubectl exec client -- curl -fsS -m 5 http://web.default.svc.cluster.local/; }
wait_for 120 get_web
get_web | grep -q nginx || fail "the Service web answers something else"

step "pods reach their node's API as kubernetes.default"
in_cluster_user() {
    [ "$(kubectl exec in-cluster -- kubectl auth whoami -o 'jsonpath={.status.userInfo.username}')" = system:serviceaccount:default:in-cluster ]
}
wait_for 120 in_cluster_user # once the cluster has signed the node's certificate for it
[ "$(kubectl exec client -- cat /var/run/secrets/kubernetes.io/serviceaccount/ca.crt)" = \
    "$(kubectl -n default get configmap kube-root-ca.crt -o 'jsonpath={.data.ca\.crt}')" ] || fail "a pod's ca.crt is not the cluster's"
# A neighbour that sends to the address through the edge's host is cut off before TLS begins (curl's 35 or 56).
docker run --rm --network "$edge_net" --cap-add NET_ADMIN --user 0 --entrypoint sh "$curl_image" -c "
    ip route add 169.254.20.11 via $edge_ip || exit
    curl -sk -m 5 -o /dev/null https://169.254.20.11:10550/
    case \$? in 35 | 56) ;; *) exit 1 ;; esac" || fail "the edge's network reaches the pods' API address"

step "the core calls a pod on the edge"
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=from-core -addext subjectAltName=DNS:from-core.default.svc \
    -keyout "$work/tls.key" -out "$work/tls.crt" 2>"$work/openssl" || fail "openssl: $(cat "$work/openssl")"
kubectl create secret tls from-core --cert="$work/tls.crt" --key="$work/tls.key"
kubectl apply -f $here/from-core.yaml
kubectl wait --for=condition=Ready pod/from-core --timeout=180s
ca_bundle=$(base64 <"$work/tls.crt" | tr -d '\n')
kubectl apply -f - <<END
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingWebhookConfiguration
metadata:
  name: from-core
webhooks:
  - name: from-core.test.2you.io
    clientConfig: {service: {namespace: default, name: from-core, path: /review}, caBundle: $ca_bundle}
    rules: [{apiGroups: [""], apiVersions: [v1], resources: [configmaps], operations: [CREATE]}]
    objectSelector: {matchLabels: {test: from-core}}
    failurePolicy: Fail
    sideEffects: None
    admissionReviewVersions: [v1]
---
apiVersion: apiregistration.k8s.io/v1
kind: APIService
metadata:
  name: v1alpha1.test.2you.io
spec:
  group: test.2you.io
  version: v1alpha1
  service: {namespace: default, name: from-core}
  caBundle: $ca_bundle
  groupPriorityMinimum: 100
  versionPriority: 100
END
# raw <path> <text>: the apiserver's answer has the text.
raw() { kubectl get --raw "$1" | grep -q "$2"; }
pod_proxy=/api/v1/namespaces/default/pods/from-core:80/proxy/
wait_for 60 raw $pod_proxy 'hello from the edge'
wait_for 60 raw /api/v1/namespaces/default/services/from-core:80/proxy/ 'hello from the edge'
wait_for 60 raw /api/v1/namespaces/default/pods/https:from-core:443/proxy/ 'hello from the edge'
wait_for 60 raw /apis/test.2you.io/v1alpha1/hello 'an API on the edge'
kubectl wait --for=condition=Available apiservice/v1alpha1.test.2you.io --timeout=60s
labelled() { # one that the webhook looks at
    printf 'apiVersion: v1\nkind: ConfigMap\nmetadata: {name: %s, namespace: default, labels: {test: from-core}}\n' "$1" | kubectl create -f -
}
says_no() {
    if labelled refused 2>"$work/refused"; then # the apiserver does not know the webhook yet
        kubectl delete configmap refused
        return 1
    fi
    cat "$work/refused"
    grep -q 'a webhook on the edge says no' "$work/refused"
}
wait_for 60 says_no
labelled let-in
# The edge's host has an address in the podCIDR too: that is no pod.
host_ip=$(kubectl get pod from-core -o 'jsonpath={.status.podIP}' | sed 's/[0-9]*$/1/')
core_dials() { docker run --rm --network "$core_host" "$curl_image" -s -m 5 -o /dev/null "http://$1/"; }
core_host=container:$core
[ "$distribution" != microk8s ] || core_host=host
core_dials "$(kubectl get pod from-core -o 'jsonpath={.status.podIP}')" || fail "the core's host does not reach the pod"
if core_dials "$host_ip:10250" || core_dials "$host_ip:10450" || core_dials "$host_ip:22"; then
    fail "the core's host reaches the edge's host by $host_ip"
fi
# Offline an API that nobody answers for would hold up others' discovery.
kubectl delete apiservice/v1alpha1.test.2you.io validatingwebhookconfiguration/from-core configmap/let-in

step "logs -f"
kubectl logs -f --tail=1 ticker >"$work/ticker" &
five_ticks() { [ "$(grep -c '^tick' "$1")" -ge 5 ]; }
wait_for 30 five_ticks "$work/ticker"
kill $! 2>/dev/null || :

step "attach"
kubectl attach ticker >"$work/attached" &
wait_for 30 five_ticks "$work/attached"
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
for check in KubeletAccess PodAccess NodeCertificates PodCertificates Authorization; do
    wait_for 180 kubectl -n 2k8s-edge wait --for="condition=edge.2you.io/$check" pod -l app.kubernetes.io/name=2k8s-hub --timeout=5s
done

if [ "$with" = hubs ]; then
    # shellcheck source=/dev/null
    . "$here/hubs.sh"
    exit
fi

step "kubectl top, with metrics-server on the network of the core's host"
# shellcheck source=/dev/null
. "$here/metrics-server.sh"
metrics_server '{op: add, path: /spec/template/spec/hostNetwork, value: true}' \
    '{op: add, path: /spec/template/spec/containers/0/args/-, value: --kubelet-insecure-tls}' \
    '{op: replace, path: /spec/template/spec/containers/0/ports/0/containerPort, value: 4443}' \
    '{op: add, path: /spec/template/spec/containers/0/args/-, value: --secure-port=4443}' # the host's kubelet has 10250
wait_for 180 tops edge-1 web
no_metrics_server

step "a restart of the kubelet"
containers() { on_edge crictl ps -q --no-trunc | sort; }
kubelet_healthy() { on_edge curl -fsS -m 5 -o /dev/null http://127.0.0.1:10248/healthz; }
# keeps_containers <service>... restarts the services, and gives the kubelet time to look at every pod.
keeps_containers() {
    containers >"$work/before"
    on_edge systemctl restart "$@"
    wait_for 60 kubelet_healthy
    sleep 40
    containers >"$work/after"
    diff "$work/before" "$work/after" || fail "a restart of $* changed containers"
    echo "a restart of $* left all $(wc -l <"$work/after") containers as they were"
}
keeps_containers kubelet.service
if [ "$with" = upgrade ]; then
    # shellcheck source=/dev/null
    . "$here/upgrade.sh"
    exit
fi

step "an outage"
# pod_uids <app>
pod_uids() { kubectl get pods -l "app=$1" -o 'jsonpath={range .items[*]}{.metadata.name}={.metadata.uid} {end}'; }
uids=$(pod_uids test)
no_limit() {
    [ -z "$(kubectl get pod web -o 'jsonpath={.spec.tolerations[*].tolerationSeconds}')" ]
}
wait_for 60 no_limit # else the core evicts the pods in a long outage
# give_token <container> gives the host the token of the ServiceAccount reader.
give_token() {
    kubectl create token reader --duration=2h | docker exec -i "$1" sh -c 'umask 077; cat >/root/token'
    kubectl -n 2k8s-edge get configmap 2k8s-kube-api-ca -o 'jsonpath={.data.ca\.crt}' | docker exec -i "$1" sh -c 'cat >/root/api-ca.crt'
}
give_token "$edge"
# read_api <container> <path> reads the node's API as the ServiceAccount reader.
read_api() {
    # shellcheck disable=SC2016 # expanded on the edge
    docker exec "$1" sh -c 'curl -fsS -m 20 --cacert /root/api-ca.crt \
        -H "Authorization: Bearer $(cat /root/token)" "https://127.0.0.1:10550$1"' sh "$2"
}
read_config() {
    read_api "$edge" /api/v1/namespaces/default/configmaps/test | grep -q '"greeting": *"hello"'
}
# told_missing: the node's API says of a ConfigMap that there is none.
told_missing() { read_api "$edge" /api/v1/namespaces/default/configmaps/missing 2>&1 | grep -q 'error: 404'; }
read_node() {
    on_edge curl -fsS -m 20 --cacert /root/api-ca.crt --cert /var/lib/kubelet/pki/kubelet-client-current.pem \
        https://127.0.0.1:10550/api/v1/nodes/edge-1 | grep -q '"name": *"edge-1"'
}
container() { on_edge crictl ps -q --no-trunc --name "^$1\$"; }
# started_again <name>... : the containers run, and are not those in $work/before.
started_again() {
    for c in "$@"; do
        id=$(container "$c")
        [ -n "$id" ] && ! grep -q "$id" "$work/before" || return 1
    done
}
# restart_host <name>... restarts the edge's host; then these containers must run again.
restart_host() {
    containers >"$work/before"
    docker restart "$edge" >/dev/null # also for on_edge2
    sleep 10 # for cgroup.service
    wait_for 300 started_again "$@"
}
offline_web() {
    on_edge crictl exec "$(container client)" curl -fsS -m 5 http://web.default.svc.cluster.local/ | grep -q nginx
}
# in_cluster lists ConfigMaps in a pod that has nothing but its ServiceAccount.
in_cluster() { on_edge crictl exec "$(container in-cluster)" kubectl get configmaps -o name | grep -qx configmap/test; }
new_cache() { echo "--cache-dir=/tmp/$(random 8)"; } # else kubectl answers from its own
api_resources() { kubectl api-resources -o name --cache-dir="$work/$(random 8)" | sort >"$work/api-resources"; }
# discovers: kubectl in the pod shows what $work/api-resources has, and the fields of a built-in and a custom resource.
discovers() {
    in_pod=$(container in-cluster)
    on_edge crictl exec "$in_pod" kubectl api-resources -o name "$(new_cache)" | sort | diff "$work/api-resources" - &&
        on_edge crictl exec "$in_pod" kubectl explain pod.spec.nodeName "$(new_cache)" | grep 'nodeName <string>' &&
        on_edge crictl exec "$in_pod" kubectl explain sites.spec.autonomySeconds "$(new_cache)" | grep 'autonomySeconds <integer>'
}
discovers_all() { api_resources && discovers; }
wait_for 60 read_config
wait_for 60 read_node
wait_for 60 told_missing
wait_for 60 in_cluster
wait_for 90 discovers_all
if [ "$with" = outage ]; then
    # shellcheck source=/dev/null
    . "$here/outage.sh"
    exit
fi
case $with in calico*)
    # shellcheck source=/dev/null
    . "$here/calico.sh"
    exit
    ;;
esac
# api_diff compares the answers of the node's API with the apiserver's.
api_diff() { "$work/apidiff" -edge-ca "$work/api-ca.crt" -via "docker exec -i $edge /root/apidiff pipe 127.0.0.1:10550" "$@"; }
on_edge cat /root/api-ca.crt >"$work/api-ca.crt"
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o "$work/apidiff" ./tests/apidiff
docker cp -q "$work/apidiff" "$edge:/root/apidiff"
api_diff
"$here/link.sh" cut
wait_for 180 read_config
wait_for 60 read_node
wait_for 60 told_missing
wait_for 60 offline_web
wait_for 60 in_cluster
wait_for 60 discovers
api_diff -offline
# The core's calls to a pod there fail at once, and the hub says of which node.
fails_at_once() {
    began=$(date +%s)
    ! kubectl get --raw $pod_proxy --request-timeout=20s && [ $(($(date +%s) - began)) -le 3 ]
}
# A call that was waiting when the tunnel went down fails at once too, for another reason: call again.
hub_names_node() {
    fails_at_once && kubectl -n 2k8s-edge logs ds/2k8s-hub -c 2k8s-hub --tail=200 | grep -q 'edge-1 has no tunnel'
}
wait_for 60 hub_names_node
keeps_containers 2k8s-kube-api.service kubelet.service # which now start from the disk
wait_for 120 read_config
wait_for 60 read_node
wait_for 60 told_missing
wait_for 60 offline_web
wait_for 60 in_cluster
wait_for 60 discovers

step "a container dies during the outage"
containers >"$work/before"
on_edge crictl stop --timeout 0 "$(container web)"
wait_for 60 started_again web
wait_for 60 offline_web

step "the edge's host restarts during the outage"
restart_host web client ticker in-cluster from-core
wait_for 120 read_config
wait_for 60 read_node
wait_for 60 told_missing
wait_for 120 offline_web
wait_for 60 in_cluster

step "reconnect"
"$here/link.sh" restore
wait_for 180 get_web
wait_for 120 kubectl wait --for=condition=EdgeConnected node/edge-1 --timeout=5s
wait_for 180 kubectl wait --for=condition=Ready node/edge-1 --timeout=5s
wait_for 120 kubectl wait --for=condition=Ready pod -l app=test --timeout=5s
kubectl exec web -- true
wait_for 60 in_cluster_user
wait_for 60 in_cluster
wait_for 120 raw $pod_proxy 'hello from the edge' # at the address that it has since
kubectl logs --tail=1 ticker | grep -q '^tick' || fail "no logs after the outage"
[ "$(pod_uids test)" = "$uids" ] || fail "the outage replaced pods: $uids became $(pod_uids test)"

if [ -n "$sites" ]; then
    step "two sites, and a node in none"
    start_host "$edge-2" edge-2
    start_host "$edge-3" edge-3
    join_node "$edge-2" edge-2 "$(site_labels site-2)" package
    join_node "$edge-3" edge-3 ''
    wait_for 90 site_status site-1 1
    wait_for 90 site_status site-2 1 # made by the hub
    kubectl apply -f $here/sites.yaml
    kubectl rollout status daemonset/everywhere --timeout=180s
    # shows <container> <nodes>: these have the endpoints that the node's API shows.
    shows() {
        got=$(read_api "$1" '/apis/discovery.k8s.io/v1/namespaces/default/endpointslices?labelSelector=kubernetes.io/service-name%3Deverywhere' |
            grep -o '"nodeName": *"[^"]*"' | cut -d'"' -f4 | sort -u | xargs)
        echo "$1 shows endpoints on: $got"
        [ "$got" = "$2" ]
    }
    give_token "$edge-2"
    give_token "$edge-3"
    wait_for 90 shows "$edge" "edge-1"
    wait_for 90 shows "$edge-2" "edge-2"
    wait_for 90 shows "$edge-3" "edge-1 edge-2 edge-3"
    # Pods of other nodes cannot be reached, so one endpoint too many would show here.
    ten_requests() {
        kubectl exec client -- sh -c 'for i in 1 2 3 4 5 6 7 8 9 10; do
            curl -fsS -m 5 -o /dev/null http://everywhere.default.svc.cluster.local/ || exit 1; done'
    }
    wait_for 90 ten_requests

    step "two nodes in one site"
    uids=$(pod_uids everywhere)
    to_site() { kubectl label --overwrite node edge-3 "topology.2you.io/site=$1" "topology.kubernetes.io/zone=$1"; }
    to_site site-1
    # The hub has Kubernetes correct the zones of the endpoints.
    wait_for 60 shows "$edge" "edge-1 edge-3"
    wait_for 60 shows "$edge-3" "edge-1 edge-3"
    wait_for 60 shows "$edge-2" "edge-2"
    wait_for 90 site_status site-1 2
    # other <jsonpath> is of the pod on edge-3.
    other() { kubectl get pods -l app=everywhere --field-selector spec.nodeName=edge-3 -o "jsonpath={.items[0]$1}"; }
    other_ip=$(other .status.podIP)
    [ -n "$other_ip" ] || fail "the pod on edge-3 has no address"
    on_other() { kubectl exec client -- curl -fsS -m 5 -o /dev/null "http://$other_ip/"; }
    requests() { kubectl logs "$(other .metadata.name)" | grep -c 'GET /' || :; }
    both_answer() {
        before=$(requests)
        ten_requests && [ "$(requests)" -gt "$before" ]
    }
    if on_other; then
        fail "a pod on edge-1 reaches one on edge-3, which this CNI does not connect"
    fi
    connect_pods "$edge" edge-1 "$edge-3" edge-3
    wait_for 30 on_other
    wait_for 60 both_answer

    step "a node goes to another site"
    to_site site-2
    wait_for 60 shows "$edge" "edge-1"
    wait_for 60 shows "$edge-3" "edge-2 edge-3"
    wait_for 60 shows "$edge-2" "edge-2 edge-3"
    [ "$(pod_uids everywhere)" = "$uids" ] || fail "the changes of the site replaced pods: $uids became $(pod_uids everywhere)"
    refreshed() { kubectl get service "$1" -o 'jsonpath={.metadata.annotations.edge\.2you\.io/zones-refreshed}'; }
    [ -n "$(refreshed everywhere)" ] || fail "the zones were not corrected by the hub"
    [ -z "$(refreshed web)" ] || fail "the hub has touched a Service whose endpoints have the right zones"
    # may <patch>: the hub may patch the Service so. Not with kubectl, which would read it first.
    server=$(kubectl config view --minify -o 'jsonpath={.clusters[0].cluster.server}')
    hub_token=$(kubectl -n 2k8s-edge create token 2k8s-hub)
    may() {
        rm -f "$work/answer"
        code=$(curl -ksS -m 20 -o "$work/answer" -w '%{http_code}' -X PATCH -H "Authorization: Bearer $hub_token" -H 'Content-Type: application/merge-patch+json' \
            -d "$1" "$server/api/v1/namespaces/default/services/everywhere?dryRun=All")
        [ "$code" = 200 ]
    }
    may '{"metadata": {"annotations": {"edge.2you.io/zones-refreshed": "x"}}}' || fail "the hub may not touch a Service: $(cat "$work/answer")"
    for patch in '{"spec": {"selector": {"app": "web"}}}' '{"spec": {"ports": [{"port": 80, "targetPort": 81}]}}' \
        '{"metadata": {"labels": {"a": "b"}}}' '{"metadata": {"annotations": {"a": "b"}}}' '{"metadata": {"finalizers": ["a.example/b"]}}' \
        '{"metadata": {"ownerReferences": [{"apiVersion": "v1", "kind": "ConfigMap", "name": "a", "uid": "b"}]}}'; do
        if may "$patch"; then fail "the hub may patch a Service with $patch"; fi
        [ "$code" = 403 ] || fail "$code instead of 403: $(cat "$work/answer")"
        grep -q 2k8s-hub-services "$work/answer" || fail "not refused by the policy: $(cat "$work/answer")"
    done

    step "two nodes with one address"
    # reaches <node>: the apiserver reaches the node's kubelet.
    reaches() { kubectl get --raw "/api/v1/nodes/$1/proxy/healthz"; }
    wait_for 90 reaches edge-2
    # Its host does not answer for the address of the other, which is on the same network.
    docker exec "$edge-2" sh -c "echo 1 >/proc/sys/net/ipv4/conf/all/arp_ignore
echo 2 >/proc/sys/net/ipv4/conf/all/arp_announce
ip link add dummy-test type dummy
ip addr add $edge_ip/32 dev dummy-test"
    kubectl label node edge-2 "edge.2you.io/node-ip=$edge_ip"
    wait_for 180 kubectl wait --for=condition=EdgeKubeletUnreachable node/edge-1 node/edge-2 --timeout=5s
    for node in edge-1 edge-2; do
        if reaches "$node"; then
            fail "$node is reached at an address that two nodes have"
        fi
        kubectl get node "$node" -o 'jsonpath={.status.conditions[?(@.type=="EdgeKubeletUnreachable")].message}' |
            grep -q "$edge_ip .*: edge-1, edge-2\$" || fail "the condition of $node does not name both"
        has_event() { kubectl get events -A --field-selector "reason=AddressShared,involvedObject.name=$node" -o name | grep -q .; }
        wait_for 30 has_event
    done
    if kubectl exec web -- true; then
        fail "exec reaches one of two nodes with one address"
    fi
    wait_for 30 reaches edge-3
    docker exec "$edge-2" 2k8s-edge-node reset
    kubectl delete node edge-2
    wait_for 60 kubectl exec web -- true
    wait_for 60 kubectl wait --for=condition=EdgeKubeletUnreachable=False node/edge-1 --timeout=5s
fi

if [ -n "$keep" ]; then
    echo "=== passed, without the removal: $distribution $2"
    exit
fi

step "removal"
if [ -n "$sites" ]; then
    kubectl delete -f $here/sites.yaml --wait=false
    kubectl delete node edge-3
    docker rm -fv "$edge-2" "$edge-3" >/dev/null
fi
kubectl delete -f $here/workload.yaml -f $here/from-core.yaml --wait=false
on_edge sh /root/join/join.sh reset
kubectl delete node edge-1
kubectl delete --ignore-not-found -f dist/2k8s-edge-daemonsets.yaml --wait=false
kubectl delete --ignore-not-found -f dist/2k8s-edge.yaml --timeout=180s
netns=container:$core
[ "$distribution" != microk8s ] || netns=host
tables=$(docker run --rm --network "$netns" --cap-add NET_ADMIN --entrypoint sh "$node_image" -c 'nft list tables; ip rule')
case $tables in *edge-hub* | *edge-pods* | *10447*) fail "the ways to the edge stay on the host: $tables" ;; esac
if on_edge ip link show type dummy | grep -E 'dummy-edge-(dns|api)'; then
    fail "addresses stay on the edge's host"
fi
echo "=== passed: $distribution $2"
