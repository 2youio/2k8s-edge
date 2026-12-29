# shellcheck shell=sh disable=SC2034,SC2154,SC2030,SC2031 # the variables are run.sh's, and changed for one command
# Read by run.sh --with calico: the edge's pods are on Calico's network, and its host restarts during an outage.
# With calico-ipam there are two edge nodes, and calico-ipam.sh goes on after the installation.

every_edge() { "$@"; }
cp deploy/node/offline-writes.yaml "$work/offline-writes.yaml"
cp "$here/calico.yaml" "$work/calico-edge.yaml"
cp "$here/workload.yaml" "$work/workload.yaml"
not_wanted='DaemonSet|Deployment|PodDisruptionBudget'
if [ "$with" = calico-ipam ]; then
    add_edge2
    # on_edge2 <command>... runs one of these functions for the second edge node.
    on_edge2() { (edge=$edge-2 node=edge-2 && "$@"); }
    every_edge() { "$@" && on_edge2 "$@"; }
    sed -i.bak 's/^enabled: .*/enabled: [calico, calico-ipam]/' "$work/offline-writes.yaml"
    sed -i.bak -e 's/"host-local", "subnet": "usePodCidr"/"calico-ipam"/' -e '/USE_POD_CIDR/d' \
        -e 's#^spec: {cidr: .*#spec: {cidr: 10.50.0.0/16, blockSize: 25, vxlanMode: Always, natOutgoing: true}#' "$work/calico-edge.yaml"
    sed -i.bak 's/nodeSelector: .*/nodeSelector: {kubernetes.io\/hostname: edge-1}/' "$work/workload.yaml"
    for f in offline-writes.yaml:'[calico, calico-ipam]' calico-edge.yaml:'"calico-ipam"' calico-edge.yaml:'blockSize: 25' workload.yaml:'hostname: edge-1'; do
        grep -qF "${f#*:}" "$work/${f%%:*}" || fail "${f%%:*} has no ${f#*:}: the original has changed"
    done
    not_wanted='DaemonSet|PodDisruptionBudget' # kube-controllers collect the garbage of the IPAM
fi

step "Calico on the edge nodes"
curl -fsSL --proto '=https' --retry 5 -o "$work/calico-all.yaml" \
    https://raw.githubusercontent.com/projectcalico/calico/v3.33.1/manifests/calico.yaml
echo "3368e62807b949438842e31f46c9b6df741731b4c755d0a622dd062b2cb20495  $work/calico-all.yaml" | sha256sum -c -
# Its DaemonSet and Deployment are for clusters that have Calico on all nodes.
awk 'BEGIN { RS = "---\n"; ORS = "---\n" } !/\nkind: ('"$not_wanted"')\n/' "$work/calico-all.yaml" >"$work/calico.yaml"
kubectl apply --server-side -f "$work/calico.yaml" >/dev/null
kubectl wait --for=condition=Established crd/tiers.crd.projectcalico.org crd/ippools.crd.projectcalico.org --timeout=60s
if [ "$with" = calico-ipam ]; then
    kubectl wait --for=condition=Established crd/ipamconfigs.crd.projectcalico.org crd/kubecontrollersconfigurations.crd.projectcalico.org --timeout=60s
    kubectl apply -f "$here/calico-ipam.yaml"
fi
kubectl -n 2k8s-edge patch configmap node-settings --type merge \
    -p "$(kubectl create configmap x --from-file=offline-writes="$work/offline-writes.yaml" --dry-run=client -o json | jq '{data}')"
has_presets() { on_edge cat /opt/2k8s-edge/etc/offline-writes.yaml | cmp - "$work/offline-writes.yaml"; }
wait_for 360 every_edge has_presets
# shellcheck disable=SC2016 # for the shell there
wait_for 180 every_edge on_edge sh -c '[ "$(stat -c %Y "/proc/$(systemctl show -P MainPID 2k8s-kube-api)")" -ge "$(stat -c %Y /opt/2k8s-edge/etc/offline-writes.yaml)" ]'
kubectl -n kube-system delete daemonset/cni-edge
kubectl apply -f "$work/calico-edge.yaml"
kubectl -n kube-system rollout status daemonset/calico-edge --timeout=300s
if [ "$with" = calico-ipam ]; then # the pods' addresses are in no podCIDR
    kubectl -n kube-system get configmap kube-proxy-edge -o json |
        jq '.data["config.yaml"] |= sub("detectLocalMode: NodeCIDR"; "detectLocalMode: InterfaceNamePrefix\ndetectLocal: {interfaceNamePrefix: cali}")' |
        kubectl apply -f -
    kubectl -n kube-system get configmap kube-proxy-edge -o yaml | grep -q 'interfaceNamePrefix: cali' || fail "kube-proxy's config is as it was"
    kubectl -n kube-system rollout restart daemonset/kube-proxy-edge
    kubectl -n kube-system rollout status daemonset/kube-proxy-edge --timeout=180s
fi
kubectl delete pod -l app=test

kubectl apply -f "$work/workload.yaml"
kubectl wait --for=condition=Ready pod -l app=test --timeout=180s
wait_for 120 get_web
[ -n "$(kubectl get pod web -o 'jsonpath={.metadata.annotations.cni\.projectcalico\.org/podIP}')" ] || fail "web is not on Calico's network"
uids=$(pod_uids)
if [ "$with" = calico-ipam ]; then
    # shellcheck source=/dev/null
    . "$here/calico-ipam.sh"
    exit
fi
calico_ready() { on_edge crictl exec "$(container calico-node)" calico component node health --felix-ready; }
# node_has <text>: calico-node has told the core of an interface like that.
node_has() { kubectl get node edge-1 -o 'jsonpath={.metadata.annotations.projectcalico\.org/Interfaces}' | grep "$1"; }
on_edge ip link add gone-later type dummy # it does not come back with the host
on_edge ip addr add 192.0.2.1/32 dev gone-later
on_edge ip link set gone-later up
wait_for 120 node_has gone-later
wait_for 60 calico_ready
wait_for 60 in_cluster

step "an outage"
docker pause "$gateway" >/dev/null
wait_for 180 offline_web
wait_for 60 in_cluster

# At its start calico-node creates Tiers, writes the node's interfaces, and lists an API that is not there.
# The CNI plugin writes to each pod.
step "the edge's host restarts during the outage"
containers >"$work/before"
docker restart "$edge" >/dev/null
sleep 10 # for cgroup.service
wait_for 300 started_again calico-node web client ticker in-cluster
wait_for 180 calico_ready
wait_for 120 offline_web
wait_for 60 in_cluster
calico=$(container calico-node)
sleep 120 # longer than it tries to write a condition of the node
[ "$(container calico-node)" = "$calico" ] || fail "calico-node does not stay up"
calico_ready || fail "calico-node is no longer ready"

connected() {
    online edge-1
    wait_for 120 kubectl wait --for=condition=Ready pod -l app=test --timeout=5s
    wait_for 120 get_web
}
step "reconnect"
docker unpause "$gateway" >/dev/null
connected
[ "$(pod_uids)" = "$uids" ] || fail "the outage replaced pods: $uids became $(pod_uids)"
forgotten() { ! node_has gone-later && node_has eth0; }
wait_for 180 forgotten
kubectl delete pod -l app=test --timeout=120s
kubectl apply -f "$work/workload.yaml"
kubectl wait --for=condition=Ready pod -l app=test --timeout=180s
wait_for 120 get_web
echo "=== passed: Calico"
