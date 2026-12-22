# shellcheck shell=sh disable=SC2154 # the variables are run.sh's
# Read by run.sh --with kubeedge: makes edge-1 a node of KubeEdge, converts it, goes back, and
# converts it again.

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
curl -fsSL --proto '=https' --retry 5 -o "$work/keadm.tar.gz" \
    "https://github.com/kubeedge/kubeedge/releases/download/$keadm_version/keadm-$keadm_version-linux-$arch.tar.gz"
echo "$keadm_sum  $work/keadm.tar.gz" | sha256sum -c -
tar -xzf "$work/keadm.tar.gz" -C "$work"
keadm=$work/keadm-$keadm_version-linux-$arch/keadm/keadm
load "$core" cloudcore "$cloudcore_digest"
load "$core" controller-manager "$controller_manager_digest"
load "$edge" installation-package "$installation_package_digest"
gateway_ip=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$edge_net\").IPAddress}}" "$gateway")
# Its DaemonSet with mosquitto does not tolerate the edge taint: a conversion must go on without it.
# No iptables-manager, which is for exec and logs. --force: helm would wait for a minute only.
"$keadm" init --kubeedge-version="$keadm_version" --kube-config="$KUBECONFIG" --advertise-address="$gateway_ip" \
    --set iptablesManager.enable=false --set controllerManager.enable=true --force
kubectl -n kubeedge rollout status deployment/cloudcore --timeout=180s
kubectl -n kubeedge rollout status deployment/kubeedge-controller-manager --timeout=180s
# kube-proxy of the core is for no edge node, of whichever kind.
kubectl -n kube-system patch daemonset kube-proxy --type=strategic -p '{"spec": {"template": {"spec": {"affinity": {"nodeAffinity": {
    "requiredDuringSchedulingIgnoredDuringExecution": {"nodeSelectorTerms": [{"matchExpressions": [
    {"key": "node-role.kubernetes.io/edge", "operator": "DoesNotExist"}]}]}}}}}}}'
kubectl -n kube-system set image daemonset/kube-proxy-edge "kube-proxy=registry.k8s.io/kube-proxy:$(on_edge /usr/bin/kubelet --version | sed 's/.* //')"

step "a KubeEdge node"
# The cgroup driver of KubeEdge's nodes is cgroupfs, in containerd too.
on_edge sed -i 's/SystemdCgroup = true/SystemdCgroup = false/' /etc/containerd/config.toml
on_edge systemctl restart containerd
# is_driver <true|false>: what containerd has for SystemdCgroup.
is_driver() {
    drivers=$(on_edge containerd config dump | grep SystemdCgroup) || fail "containerd names no cgroup driver"
    ! echo "$drivers" | grep -v "= $1\$" || fail "SystemdCgroup of containerd is not $1"
}
is_driver false
has_token() { [ -n "$(kubectl -n kubeedge get secret tokensecret -o 'jsonpath={.data.tokendata}')" ]; }
wait_for 60 has_token
docker cp -q "$keadm" "$edge:/usr/local/bin/keadm"
# keadm wants sudo. The rest is what run.sh gives the kubelet: a cgroup of its own, no limits of the disk.
on_edge sh -c 'printf "#!/bin/sh\nexec \"\$@\"\n" >/usr/local/bin/sudo && chmod 755 /usr/local/bin/sudo'
on_edge keadm join --kubeedge-version="$keadm_version" --cloudcore-ipport="$gateway_ip:10000" --edgenode-name=edge-1 \
    --token="$(kubectl -n kubeedge get secret tokensecret -o 'jsonpath={.data.tokendata}' | base64 -d)" \
    --labels=example.com/kept=yes \
    --set modules.edged.tailoredKubeletConfig.cgroupRoot=/kubelet \
    --set modules.edged.tailoredKubeletConfig.imageGCHighThresholdPercent=100 \
    --set 'modules.edged.tailoredKubeletConfig.evictionHard={"imagefs.available":"0%","nodefs.available":"0%","nodefs.inodesFree":"0%"}'
has_edge_cidr() { [ -n "$(kubectl get node edge-1 -o 'jsonpath={.spec.podCIDR}')" ]; }
wait_for 120 has_edge_cidr
# The network of KubeEdge's nodes is not KubeEdge's business.
docker exec -i "$edge" sh -c 'cat >/etc/cni/net.d/20-test.conflist.new && mv /etc/cni/net.d/20-test.conflist.new /etc/cni/net.d/20-test.conflist' <<END
{"cniVersion": "0.4.0", "name": "test", "plugins": [
  {"type": "ptp", "ipMasq": true, "ipam": {"type": "host-local", "ranges": [[{"subnet": "$(kubectl get node edge-1 -o 'jsonpath={.spec.podCIDR}')"}]], "routes": [{"dst": "0.0.0.0/0"}]}}]}
END
wait_for 180 kubectl wait --for=condition=Ready node/edge-1 --timeout=5s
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
spec: {nodes: [edge-1]}
END
in_site() { [ "$(node '.metadata.labels.topology\.2you\.io/site}/{.metadata.labels.topology\.kubernetes\.io/zone')" = site-1/site-1 ]; }
kubectl apply -f dist/2k8s-edge-kubeedge.yaml # 2k8s-hub looks for KubeEdge once a minute
wait_for 180 in_site
wait_for 60 kubectl get site site-1
kubectl patch site site-1 --type=merge -p '{"spec": {"podCIDR": "10.201.0.0/24"}}'
count() { [ "$(kubectl -n 2k8s-edge get configmap kubeedge-nodes -o 'jsonpath={.data.count}')" = "$1" ]; }
wait_for 60 count 1

step "the policies for the hub's Jobs"
as_hub=--as=system:serviceaccount:2k8s-edge:2k8s-hub
# only_there <namespace>: without its parameter a policy refuses the hub's Jobs there, and nobody's elsewhere.
only_there() {
    no_parameter() { kubectl -n "$1" create job x --image=x --dry-run=server "$as_hub" 2>&1 | grep -q 'no params found'; }
    wait_for 60 no_parameter "$1" # until then the policy is not in force
    kubectl -n default create job x --image=x --dry-run=server || fail "without its parameter, the policy of $1 refuses the Jobs of others"
}
only_there 2k8s-edge # there is no convert-settings yet
kubectl apply -f dist/2k8s-edge-host-step.yaml
only_there 2k8s-edge-host # nor a PodTemplate

step "applications on KubeEdge"
kubectl apply -f "$here/kubeedge-workload.yaml"
none_terminating() {
    ending=$(kubectl get pods -A --field-selector spec.nodeName=edge-1 -o json |
        jq -r '.items[] | select(.metadata.deletionTimestamp) | "\(.metadata.namespace)/\(.metadata.name)"') || return 1
    echo "$ending"
    [ -z "$ending" ]
}
# is_node <kubelet version, a pattern> <what runs> <what does not>
is_node() {
    is_well
    # shellcheck disable=SC2254 # a pattern
    case $(node .status.nodeInfo.kubeletVersion) in $1) ;; *) fail "edge-1 runs $(node .status.nodeInfo.kubeletVersion), not $1" ;; esac
    on_edge systemctl is-active "$2.service" || fail "$2 does not run"
    ! on_edge systemctl is-active "$3.service" || fail "$3 runs too"
    [ "$(node .metadata.uid)" = "$node_uid" ] || fail "edge-1 is another Node now"
    [ "$(node '.metadata.labels.example\.com/kept')" = yes ] || fail "edge-1 has lost a label"
    in_site || fail "edge-1 has left its site"
    kubectl rollout status daemonset/agent --timeout=300s
    kubectl rollout status deployment/web --timeout=300s
    wait_for 120 none_terminating # those of the other kubelet too
}
is_kubeedge() {
    is_node '*-kubeedge-*' edgecore kubelet
    is_driver false
}
is_kubeedge

step "a conversion that fails"
docker build --quiet --platform "linux/$arch" -f Dockerfile.convert -t 2k8s-edge-convert:test .
docker save 2k8s-edge-convert:test | docker exec -i "$edge" ctr -n k8s.io images import - >/dev/null
docker cp -q "$edge:/usr/bin/kubelet" "$work/kubelet"
kubelet_version=$(on_edge /usr/bin/kubelet --version | sed 's/.* //')
{
    add_release "kubelet-$kubelet_version" "kubelet-$kubelet_version" "$work/kubelet"
    add_release "v$version" "2k8s-kube-api-$version" "dist/2k8s-kube-api-$version-linux-$arch"
} >"$work/sums"
sed '/  kubelet-/s/^......../00000000/' "$work/sums" >"$work/sums-broken"
serve_releases "$edge"
kubectl -n 2k8s-edge create configmap edge-artifacts --from-file=test="$work/sums" --from-file=broken="$work/sums-broken"
kubectl -n 2k8s-edge create configmap convert-settings --from-literal=image=docker.io/library/2k8s-edge-convert:test \
    --from-literal=hub-url="wss://$gateway:10443/tunnel" --from-literal=releases-url="$releases_url" \
    --from-literal=renew-pod-cidrs=true
# convert <name> <build>
convert() {
    kubectl apply -f - <<END
apiVersion: edge.2you.io/v1alpha1
kind: EdgeNodeUpgrade
metadata: {name: $1}
spec:
  mode: Convert
  build: $2
  versions: {kubelet: $kubelet_version, kubeApi: $version}
  nodes: [edge-1]
  settleTime: 10s
  drainTimeout: 3m
  nodeTimeout: 15m
END
}
edgecore_pid() { on_edge systemctl show -p MainPID edgecore.service; }
pid=$(edgecore_pid)
convert broken broken
completes broken NodesFailed
case $(failure_of broken) in *sha256*) ;; *) fail "broken failed for another reason: $(failure_of broken)" ;; esac
[ "$(edgecore_pid)" = "$pid" ] || fail "edgecore was restarted"
# A new Node under KubeEdge, the only one of this test: it needs a podCIDR of the site.
[ "$(node .metadata.uid)" != "$node_uid" ] || fail "edge-1 still has its old Node"
node_uid=$(node .metadata.uid)
cidr=$(node .spec.podCIDR)
case $cidr in 10.201.0.*/26) ;; *) fail "the podCIDR of edge-1 is $cidr" ;; esac
is_kubeedge
wait_for 60 count 1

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
    wait_for 60 count 0
}

step "the conversion"
convert there test
completes there Succeeded
is_converted

step "the way back"
revert() {
    kubectl apply -f - <<END
apiVersion: edge.2you.io/v1alpha1
kind: EdgeNodeUpgrade
metadata: {name: $1}
spec: {mode: Revert, nodes: [edge-1], settleTime: 10s, drainTimeout: 3m, nodeTimeout: 15m}
END
}
revert back
completes back Succeeded
is_kubeedge
wait_for 60 count 1

step "once more"
convert again test
completes again Succeeded
is_converted

# Each begins as soon as the hub says that the one before has ended, whatever the host still does.
# In the second round the hub is killed while the host switches, once the other kubelet has started: before
# that a hub that is away has the host stay as it is.
kill_hub() { # <the service that starts>
    wait_for 300 on_edge systemctl is-active "$1.service"
    kubectl -n 2k8s-edge delete pod -l app.kubernetes.io/name=2k8s-hub --grace-period=0 --force
}
step "back and forth without a pause"
for i in 1 2 3; do
    revert "back-$i"
    if [ "$i" = 2 ]; then kill_hub edgecore; fi
    completes "back-$i" Succeeded
    convert "there-$i" test
    if [ "$i" = 2 ]; then kill_hub kubelet; fi
    completes "there-$i" Succeeded
done
is_converted
echo "=== passed: a conversion from KubeEdge $keadm_version"
