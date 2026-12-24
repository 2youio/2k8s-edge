# shellcheck shell=sh disable=SC2154 # the variables are run.sh's
# Read by run.sh --with kubeedge: makes edge-1 a node of KubeEdge, converts it, goes back, and
# converts it again. edge-2, in the same site, stays with KubeEdge.

# shellcheck source=/dev/null
. "$here/releases.sh"

keadm_version=v1.23.1 # the Kubernetes of run.sh must be one that it supports
case $arch in
amd64) keadm_sum=9866bd95d83e53f3a0bbb6253e908811e0574f57c76266da485d2987e9126009 ;;
arm64) keadm_sum=782462ab6e56815abb146e5d3d44798e5bc56e20351f94f497f5ed03679bb5bc ;;
*) fail "no keadm for $arch" ;;
esac
cloudcore_digest=sha256:17c68dd34177dc4d76743106e11be1c4446fd081338e29cf21c6f66b3e856fd1
controller_manager_digest=sha256:a657aa455adb6e3843bbfe7065cc3776cc99c937a272d8285d8c582c6f6aea67
installation_package_digest=sha256:20a573f0dd456940675d38b185ff4137fb62a948dc27fa0a7278d626fefb231d

# load <container> <name> <digest> gets an image of KubeEdge under the tag that keadm wants.
load() {
    docker exec "$1" ctr -n k8s.io images pull "docker.io/kubeedge/$2@$3" >/dev/null
    docker exec "$1" ctr -n k8s.io images tag "docker.io/kubeedge/$2@$3" "docker.io/kubeedge/$2:$keadm_version" >/dev/null
}

step "KubeEdge $keadm_version"
fetch "https://github.com/kubeedge/kubeedge/releases/download/$keadm_version/keadm-$keadm_version-linux-$arch.tar.gz" \
    "$keadm_sum" "$work/keadm.tar.gz"
tar -xzf "$work/keadm.tar.gz" -C "$work"
keadm=$work/keadm-$keadm_version-linux-$arch/keadm/keadm
load "$core" cloudcore "$cloudcore_digest"
load "$core" controller-manager "$controller_manager_digest"
gateway_ip=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$edge_net\").IPAddress}}" "$gateway")
# Its DaemonSet with mosquitto does not tolerate the edge taint: a conversion must go on without it.
# No iptables-manager, which is for exec and logs. --force: helm would wait for a minute only.
"$keadm" init --kubeedge-version="$keadm_version" --kube-config="$KUBECONFIG" --advertise-address="$gateway_ip" \
    --set iptablesManager.enable=false --set controllerManager.enable=true --set cloudCore.modules.dynamicController.enable=true --force
kubectl -n kubeedge rollout status deployment/cloudcore --timeout=180s
kubectl -n kubeedge rollout status deployment/kubeedge-controller-manager --timeout=180s
# kube-proxy of the core is for no edge node, of whichever kind.
kubectl -n kube-system patch daemonset kube-proxy --type=strategic -p '{"spec": {"template": {"spec": {"affinity": {"nodeAffinity": {
    "requiredDuringSchedulingIgnoredDuringExecution": {"nodeSelectorTerms": [{"matchExpressions": [
    {"key": "node-role.kubernetes.io/edge", "operator": "DoesNotExist"}]}]}}}}}}}'
kubectl -n kube-system set image daemonset/kube-proxy-edge "kube-proxy=registry.k8s.io/kube-proxy:$(on_edge /usr/bin/kubelet --version | sed 's/.* //')"

step "two KubeEdge nodes"
# is_driver <true|false>: what containerd has for SystemdCgroup.
is_driver() {
    drivers=$(on_edge containerd config dump | grep SystemdCgroup) || fail "containerd names no cgroup driver"
    ! echo "$drivers" | grep -v "= $1\$" || fail "SystemdCgroup of containerd is not $1"
}
has_token() { [ -n "$(kubectl -n kubeedge get secret tokensecret -o 'jsonpath={.data.tokendata}')" ]; }
wait_for 60 has_token
has_edge_cidr() { [ -n "$(pod_range "$1")" ]; }
# join_kubeedge <container> <node>
join_kubeedge() {
    load "$1" installation-package "$installation_package_digest"
    # The cgroup driver of KubeEdge's nodes is cgroupfs, in containerd too.
    docker exec "$1" sed -i 's/SystemdCgroup = true/SystemdCgroup = false/' /etc/containerd/config.toml
    docker exec "$1" systemctl restart containerd
    docker cp -q "$keadm" "$1:/usr/local/bin/keadm"
    # keadm wants sudo. The rest is what run.sh gives the kubelet: a cgroup of its own, no limits of the disk.
    docker exec "$1" sh -c 'printf "#!/bin/sh\nexec \"\$@\"\n" >/usr/local/bin/sudo && chmod 755 /usr/local/bin/sudo'
    docker exec "$1" keadm join --kubeedge-version="$keadm_version" --cloudcore-ipport="$gateway_ip:10000" --edgenode-name="$2" \
        --token="$(kubectl -n kubeedge get secret tokensecret -o 'jsonpath={.data.tokendata}' | base64 -d)" \
        --labels=example.com/kept=yes \
        --set modules.metaManager.metaServer.enable=true \
        --set modules.edged.tailoredKubeletConfig.cgroupRoot=/kubelet \
        --set modules.edged.tailoredKubeletConfig.imageGCHighThresholdPercent=100 \
        --set 'modules.edged.tailoredKubeletConfig.evictionHard={"imagefs.available":"0%","nodefs.available":"0%","nodefs.inodesFree":"0%"}'
    wait_for 120 has_edge_cidr "$2"
    # The network of KubeEdge's nodes is not KubeEdge's business.
    docker exec -i "$1" sh -c 'cat >/etc/cni/net.d/20-test.conflist.new && mv /etc/cni/net.d/20-test.conflist.new /etc/cni/net.d/20-test.conflist' <<END
{"cniVersion": "0.4.0", "name": "test", "plugins": [
  {"type": "ptp", "ipMasq": true, "ipam": {"type": "host-local", "ranges": [[{"subnet": "$(pod_range "$2")"}]], "routes": [{"dst": "0.0.0.0/0"}]}}]}
END
    wait_for 180 kubectl wait --for=condition=Ready "node/$2" --timeout=5s
}
join_kubeedge "$edge" edge-1
is_driver false
start_host "$edge-2" edge-2
join_kubeedge "$edge-2" edge-2
# With podCIDRs outside of its own range, kube-controller-manager would not start again.
docker exec "$core" sh -c 'f=/etc/kubernetes/manifests/kube-controller-manager.yaml
    sed s/--allocate-node-cidrs=true/--allocate-node-cidrs=false/ $f >/tmp/manager.yaml && cat /tmp/manager.yaml >$f'
gives_no_cidrs() {
    kubectl -n kube-system get pods -l component=kube-controller-manager -o 'jsonpath={.items[*].spec.containers[0].command}' |
        grep -q -e --allocate-node-cidrs=false || return 1
    kubectl -n kube-system wait --for=condition=Ready pods -l component=kube-controller-manager --timeout=5s
}
wait_for 180 gives_no_cidrs
node_uid=$(node .metadata.uid)

step "a NodeGroup becomes a site"
kubectl apply -f - <<END
apiVersion: apps.kubeedge.io/v1alpha1
kind: NodeGroup
metadata: {name: site-1}
spec: {nodes: [edge-1, edge-2]}
END
in_site() { [ "$(kubectl get node "$1" -o 'jsonpath={.metadata.labels.topology\.2you\.io/site}/{.metadata.labels.topology\.kubernetes\.io/zone}')" = site-1/site-1 ]; }
kubectl apply -f dist/2k8s-edge-kubeedge.yaml # 2k8s-hub looks for KubeEdge once a minute
wait_for 180 in_site edge-1
wait_for 60 in_site edge-2
wait_for 60 kubectl get site site-1
kubectl patch site site-1 --type=merge -p '{"spec": {"podCIDR": "10.201.0.0/24"}}'

step "applications on KubeEdge"
kubectl apply -f "$here/kubeedge-workload.yaml"
reader_token=$(kubectl create token reader --duration=3h)
none_terminating() {
    ending=$(kubectl get pods -A --field-selector spec.nodeName=edge-1 -o json |
        jq -r '.items[] | select(.metadata.deletionTimestamp) | "\(.metadata.namespace)/\(.metadata.name)"') || return 1
    echo "$ending"
    [ -z "$ending" ]
}
# shellcheck disable=SC2254 # a pattern
has_kubelet() { case $(node .status.nodeInfo.kubeletVersion) in $1) ;; *) return 1 ;; esac }
# is_node <kubelet version, a pattern> <what runs> <what does not>
is_node() {
    is_well
    wait_for 60 has_kubelet "$1" # after a switch the Node has the other one's version for a moment
    on_edge systemctl is-active "$2.service" || fail "$2 does not run"
    ! on_edge systemctl is-active "$3.service" || fail "$3 runs too"
    [ "$(node .metadata.uid)" = "$node_uid" ] || fail "edge-1 is another Node now"
    [ "$(node '.metadata.labels.example\.com/kept')" = yes ] || fail "edge-1 has lost a label"
    in_site edge-1 || fail "edge-1 has left its site"
    kubectl rollout status daemonset/agent --timeout=300s
    kubectl rollout status deployment/web --timeout=300s
    kubectl rollout status daemonset/everywhere --timeout=300s
    wait_for 120 none_terminating # those of the other kubelet too
    see_site edge-1 edge-2
}
# shows <container> <node>...: the API on this host, of either kind, has the endpoints on these nodes. Read is what
# has the whole site there: cloudcore 1.23 does not filter EndpointSlices before a node has asked it for a custom
# resource, and in Endpoints 2k8s-kube-api shows only the node's own.
# shellcheck disable=SC2016 # for the shell of the host
shows() {
    got=$(echo "$reader_token" | docker exec -i "$1" sh -c '
        read -r token
        if systemctl is-active --quiet edgecore.service; then
            curl -fsS -m 20 http://127.0.0.1:10550/api/v1/namespaces/default/endpoints
        else
            curl -fsS -m 20 --cacert /var/lib/2k8s-kube-api/pki/local-ca.crt -H "Authorization: Bearer $token" \
                https://127.0.0.1:10550/apis/discovery.k8s.io/v1/namespaces/default/endpointslices?labelSelector=kubernetes.io/service-name%3Deverywhere
        fi') || return 1
    host=$1
    shift
    got=$(printf '%s' "$got" | jq -r '[.items[] | (select(.metadata.name == "everywhere") | .subsets[]?.addresses[]?),
        (.endpoints[]? | select(.conditions.ready)) | .nodeName] | sort | join(" ")')
    echo "$host shows endpoints on: $got"
    [ "$got" = "$*" ]
}
# see_site <node>...: both nodes of the site have the endpoints on these nodes, and not the one on the core's.
# Pods of the two kinds of node need not reach each other, so nothing is sent there.
see_site() {
    wait_for 120 shows "$edge" "$@"
    wait_for 120 shows "$edge-2" "$@"
}
is_kubeedge() {
    is_node '*-kubeedge-*' edgecore kubelet
    is_driver false
}
is_kubeedge

step "a conversion of a wrong build"
join_files
cp deploy/kubeedge/convert.sh "$work/join/" # it finds the files of node/ in its own directory too
add_current >"$work/join/sums"
sed '/  kubelet-/s/^......../00000000/' "$work/join/sums" >"$work/join/sums-broken"
serve_releases "$edge"
kubectl -n 2k8s-edge create configmap edge-artifacts --from-file=test="$work/join/sums"
for sums in sums sums-broken; do
    cat >"$work/join/values-$sums" <<END
NODE_NAME=edge-1
HUB_URL=wss://$gateway:10443/tunnel
HUB_CA=hub-ca.crt
CLUSTER_CA=cluster-ca.crt
CLIENT_CA=client-ca.crt
KUBELET_VERSION=$kubelet_version
KUBELET_CONFIG=kubelet-config.yaml
RELEASES_URL=$releases_url
SUMS=$sums
END
done
docker cp -q "$work/join" "$edge:/root/join"
# on_host <option of docker exec or ""> <arguments of convert.sh>...
on_host() {
    input=$1
    shift
    # shellcheck disable=SC2086 # nothing if it is empty
    docker exec $input "$edge" sh /root/join/convert.sh "$@"
}
with_token() { printf '%s\n' "$token" | on_host -i "$@"; }
edgecore_pid() { on_edge systemctl show -p MainPID edgecore.service; }
pid=$(edgecore_pid)
new_token
ends_with 2 with_token check 2k8s-edge -f /root/join/values-sums-broken
because '*sha256*'
ends_with 0 on_host "" check kubeedge # it is one already
ends_with 0 with_token check 2k8s-edge -f /root/join/values-sums
[ "$(edgecore_pid)" = "$pid" ] || fail "edgecore was restarted"
is_kubeedge

# node_sh <exit code> <command> <option>...
node_sh() {
    code=$1 command=$2
    shift 2
    ends_with "$code" sh deploy/kubeedge/node.sh "$command" --node edge-1 "$@"
}
taint=example.com/maintenance
none_there() { [ -z "$(kubectl get pods --field-selector spec.nodeName=edge-1 -o name)" ]; }
# empty_node takes the pods off, those of DaemonSets too.
empty_node() {
    kubectl cordon edge-1
    kubectl drain edge-1 --ignore-daemonsets --delete-emptydir-data --timeout=180s
    kubectl taint node edge-1 "$taint=:NoExecute" --overwrite
    wait_for 120 none_there
}
fill_node() {
    # The config of the other side's network makes the node Ready too, and pods would get addresses from that.
    kubectl -n kube-system rollout status daemonset/cni-edge --timeout=180s
    kubectl taint node edge-1 "$taint:NoExecute-"
    kubectl uncordon edge-1
}
has_stopped() { # the old side; or all has ended
    phase=$(on_host "" status | sed -n 's/^phase=//p')
    echo "$phase"
    [ "$phase" != prepare ]
}
late= # if set, begin tells the cluster 30 s after the new kubelet has written its version
reports_other() {
    reports=$(node .status.nodeInfo.kubeletVersion) || return 1
    [ "$reports" != "$version_before" ]
}
# begin_host <2k8s-edge|kubeedge> <id> starts a switch, which does not end before the cluster is told.
begin_host() {
    version_before=$(node .status.nodeInfo.kubeletVersion)
    new_token
    ends_with 4 with_token start "$1" -f /root/join/values-sums --id "$2" --until "$(($(date +%s) + 900))"
    wait_for 600 has_stopped
}
# begin <2k8s-edge|kubeedge> <id> tells the cluster too.
begin() {
    begin_host "$@"
    if [ -n "$late" ]; then
        wait_for 300 reports_other
        sleep 30
        ends_with 4 on_host "" status # it waits for this
    fi
    node_sh 0 "$1"
}
# switch <2k8s-edge|kubeedge> <id> ["kill the hub"]
switch() {
    empty_node
    begin "$1" "$2"
    if [ "${3:-}" = "kill the hub" ]; then
        kubectl -n 2k8s-edge delete pod -l app.kubernetes.io/name=2k8s-hub --grace-period=0 --force
    fi
    ends_with 0 on_host "" status --wait 900
    ends_with 0 on_host "" status # again
    fill_node
}

step "another podCIDR"
empty_node
timeout -s KILL 2 sh deploy/kubeedge/node.sh renew --node edge-1 --copy default/edge-1-renew || : # killed, or done
node_sh 0 renew --copy default/edge-1-renew
[ "$(node .metadata.uid)" != "$node_uid" ] || fail "edge-1 still has its old Node"
[ -z "$(node .spec.podCIDR)" ] || fail "edge-1 has a podCIDR"
node_uid=$(node .metadata.uid)

step "a conversion that is killed"
begin 2k8s-edge killed
wait_for 300 on_edge systemctl is-active kubelet.service
# An error if a process of the unit ends by itself meanwhile: how the switch has ended is what counts.
on_edge systemctl kill -s KILL 2k8s-edge-convert.service || :
ends_with 3 on_host "" status --wait 900
because 'the switch was ended: signal*'
node_sh 0 kubeedge
fill_node
is_kubeedge

# reboots <2k8s-edge|kubeedge> <the first unit of that side> cuts the host's power while the switch to it waits for the cluster.
reboots() {
    empty_node
    see_site edge-2
    begin_host "$1" "reboot-$1"
    wait_for 300 on_edge systemctl is-active "$2"
    cut_power "$edge"
    ends_with 3 on_host "" status --wait 60
    because 'the host was started again during the switch'
}
step "a conversion with a reboot in the middle"
reboots 2k8s-edge kubelet.service
node_sh 0 kubeedge
fill_node
is_kubeedge
case $(node .spec.podCIDR) in 10.201.0.*/26) ;; *) fail "the podCIDR of edge-1 is $(node .spec.podCIDR)" ;; esac

is_converted() {
    is_node "$kubelet_version" kubelet edgecore
    is_driver true
    wait_for 60 kubectl wait --for=condition=EdgeConnected node/edge-1 --timeout=5s
    for ds in cni-edge kube-proxy-edge coredns-edge; do
        kubectl -n kube-system rollout status "daemonset/$ds" --timeout=180s
    done
    case $(kubectl get pods -l app=web -o 'jsonpath={.items[*].status.podIP}') in *10.201.0.*) ;; *) fail "web has no address of the site" ;; esac
    wait_for 240 kubectl exec deployment/web -- true # the kubelet's serving certificate comes a little later
    for pod in deployment/web daemonset/agent; do
        kubectl exec "$pod" -- echo hello | grep -q hello || fail "no exec in $pod"
        kubectl logs --tail=1 "$pod" | grep -q '^tick' || fail "no logs of $pod"
    done
}

step "the conversion, with a Node that is told late"
late=yes
switch 2k8s-edge there
is_converted
ends_with 0 sh deploy/scripts/upgrade-node.sh --node edge-1 --build test --kubelet "$kubelet_version" --kube-api "$version"
[ "$(node '.metadata.labels.2you\.io/version')" = test ] || fail "edge-1 has not the label of its build"

step "the way back, with a containerd and a runc that the node agent has put there"
# The host's own files as a release of the same version, so that it is a supported step whatever kind's image has.
own=$(on_edge crictl version | sed -n 's/^RuntimeVersion: *v//p')
mkdir "$work/bin"
for file in containerd containerd-shim-runc-v2 ctr; do docker cp -q "$edge:/usr/local/bin/$file" "$work/bin/$file"; done
tar -czf "$work/containerd.tar.gz" -C "$work" bin
docker cp -q "$edge:$(on_edge sh -c 'command -v runc')" "$work/runc"
{
    cat "$work/join/sums"
    add_release "containerd-$own" "containerd-$own" "$work/containerd.tar.gz" .tar.gz
    add_release runc-1.0.0-test runc-1.0.0-test "$work/runc"
} >"$work/sums-runtime"
docker cp -q "$work/releases/." "$releases:/releases"
kubectl -n 2k8s-edge patch configmap edge-artifacts --type merge -p "$(jq -n --rawfile sums "$work/sums-runtime" '{data: {runtime: $sums}}')"
ends_with 0 sh deploy/scripts/upgrade-node.sh --node edge-1 --build runtime --kubelet "$kubelet_version" --kube-api "$version" \
    --containerd "$own" --runc 1.0.0-test --drain --evict-daemonsets "$taint"
[ "$(containerd_file "$edge")" = "/opt/2k8s-edge/containerd-$own/containerd" ] || fail "containerd is $(containerd_file "$edge")"
switch kubeedge back
late=
is_kubeedge
[ "$(containerd_file "$edge")" = /usr/local/bin/containerd ] || fail "after the way back, containerd is $(containerd_file "$edge")"
sleep 45 # 2k8s-hub writes that a tunnel is gone after 30 s
conditions=$(node '.status.conditions[*].type')
case $conditions in *Edge*) fail "the KubeEdge node has conditions of a 2k8s-edge node: $conditions" ;; *Ready*) ;; *) fail "edge-1 has no conditions" ;; esac

step "once more"
switch 2k8s-edge again
is_converted

step "a way back with a reboot in the middle"
reboots kubeedge edgecore.service
node_sh 0 2k8s-edge
fill_node
is_converted

# In the second round the hub is killed while the host switches.
step "back and forth without a pause"
for i in 1 2 3; do
    kill=
    [ "$i" != 2 ] || kill="kill the hub"
    switch kubeedge "back-$i" "$kill"
    switch 2k8s-edge "there-$i" "$kill"
done
is_converted
echo "=== passed: a conversion from KubeEdge $keadm_version"
