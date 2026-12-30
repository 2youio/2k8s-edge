# shellcheck shell=sh disable=SC2154,SC2030,SC2031 # the variables are run.sh's, and changed for one command
# Read by calico.sh, once Calico is there: the pods of two edge nodes have addresses of Calico's own IPAM, also those
# that start during an outage. No two may have the same, and after it the core has what the nodes have given.

collect_more() { save calico-kube-controllers kubectl -n kube-system logs deploy/calico-kube-controllers --tail=-1; save ipam ipam_state; }
ipam_state() { kubectl get ipamblocks,ipamhandles,blockaffinities,ipamconfigs,kubecontrollersconfigurations -o yaml; }
node='edge-1' # edge-2 within on_edge2 of calico.sh

ipam_objects() { kubectl get "$1.crd.projectcalico.org" -o json; }
# recorded: the addresses of pods that the core has for the node, as "<address> <pod>".
recorded() {
    ipam_objects ipamblocks | jq -r --arg node "$node" '
        .items[].spec | (.cidr | capture("(?<net>.*[.])(?<first>[0-9]+)/")) as $at | . as $block
        | .allocations | to_entries[] | select(.value != null) | $block.attributes[.value].secondary as $of
        | select($of.node == $node and $of.pod) | "\($at.net)\(($at.first | tonumber) + .key) \($of.pod)"' | sort
}
# given: those that the pods on the node have.
given() {
    # shellcheck disable=SC2016 # for the shell there
    on_edge sh -c 'for id in $(crictl pods -q --state ready); do crictl inspectp -o json "$id"; done' | jq -r '
        .status | select(.linux.namespaces.options.network == "POD") | "\(.network.ip) \(.metadata.name)"' | sort
}
# has_pods <number>: so many pods have an address, each its own, and one of the node's block.
has_pods() {
    given >"$work/given" && [ "$(wc -l <"$work/given")" -eq "$1" ] && ! grep -v '^10[.]5[01][.]' "$work/given"
}
no_address_twice() {
    twice=$({ given && on_edge2 given; } | cut -d' ' -f1 | sort | uniq -d)
    [ -z "$twice" ] || fail "more than one pod has $twice"
}
# agrees <number>: so many pods have an address, and the core has the same.
agrees() { has_pods "$1" && recorded | diff - "$work/given"; }
blocks() { ipam_objects ipamblocks | jq -r --arg host "host:$node" '.items[] | select(.spec.affinity == $host) | .metadata.name'; }
has_block() { [ "$(blocks | wc -l)" -eq 1 ]; }
# delivered <status>: the Node has the condition so; it has none before something was not delivered.
delivered() {
    kubectl get node "$node" -o json | jq -e --arg is "$1" '
        [.status.conditions[] | select(.type == "EdgeLocalWritesDelivered").status][0] // "True" | . == $is'
}
# new_sandboxes: the node's pods lose their sandboxes, and get others.
new_sandboxes() {
    containers >"$work/before"
    # One fails if the kubelet stops it too. started_again tells whether all are new.
    # shellcheck disable=SC2016 # for the shell there
    on_edge sh -c 'for id in $(crictl pods -q --state ready --label ipam=test); do crictl --timeout 60s stopp "$id" || :; done' >/dev/null
    wait_for 180 started_again ipam-1 ipam-2 ipam-3 ipam-4
}
rolled_out() { for n in 1 2 3 4; do kubectl rollout status "daemonset/ipam-$n" --timeout=180s; done; }
# start_outage waits until the nodes have noticed it.
start_outage() {
    docker pause "$gateway" >/dev/null
    sleep 45
}
# end_outage <node> waits until the node is back.
end_outage() {
    docker unpause "$gateway" >/dev/null
    online "$1"
}
# not_delivered <text>: the Node of edge-2 names what was not, and cleared takes it off.
not_delivered() {
    wait_for 60 on_edge2 delivered False
    message=$(kubectl get node edge-2 -o 'jsonpath={.status.conditions[?(@.type=="EdgeLocalWritesDelivered")].message}')
    echo "$message"
    case $message in *"$1"*"restart the node's pods"*) ;; *) fail "the condition does not name $1, or not what to do" ;; esac
}
cleared() {
    kubectl annotate --overwrite node edge-2 "$(echo "$message" | grep -o 'edge.2you.io/local-writes-cleared=[0-9]*')"
    wait_for 60 on_edge2 delivered True
}
# reaches_other: a pod on edge-1 reaches one on edge-2.
reaches_other() { on_edge crictl exec "$(container client)" curl -fsS -m 5 -o /dev/null "http://$other_web/"; }

step "pods on two nodes with Calico's IPAM"
for n in 1 2 3 4; do
    sed "s/NAME/ipam-$n/" <<'END'
---
apiVersion: apps/v1
kind: DaemonSet
metadata: {name: NAME}
spec:
  selector: {matchLabels: {app: NAME}}
  template:
    metadata: {labels: {app: NAME, ipam: test}}
    spec:
      nodeSelector: {node-role.kubernetes.io/edge: ""}
      tolerations: [{key: node-role.kubernetes.io/edge, operator: Exists}]
      terminationGracePeriodSeconds: 1
      containers: [{name: NAME, image: "docker.io/library/nginx:1.31-alpine"}]
END
done | kubectl apply -f -
rolled_out
here_pods=$(given | wc -l) # with those of workload.yaml
there_pods=$(on_edge2 given | wc -l)
[ "$here_pods" -ge 8 ] && [ "$there_pods" -ge 4 ] || fail "$here_pods and $there_pods pods have an address"
wait_for 60 agrees "$here_pods"
wait_for 60 on_edge2 agrees "$there_pods"
has_block || fail "edge-1 has the blocks $(blocks)"
on_edge2 has_block || fail "edge-2 has the blocks $(on_edge2 blocks)"
no_address_twice
other_web=$(on_edge2 given | sed -n 's/ ipam-1-.*//p')
wait_for 60 reaches_other

step "an outage: one host restarts, on the other all pods get new sandboxes"
start_outage
wait_for 180 offline_web
restart_host calico-node web client ipam-1 ipam-2 ipam-3 ipam-4
on_edge2 new_sandboxes
wait_for 120 has_pods "$here_pods"
wait_for 120 on_edge2 has_pods "$there_pods"
no_address_twice
wait_for 120 offline_web
other_web=$(on_edge2 given | sed -n 's/ ipam-1-.*//p')
wait_for 120 reaches_other
# Addresses given in the outage are freed in it, and given again.
for _ in 1 2 3; do
    new_sandboxes
    wait_for 120 has_pods "$here_pods"
    no_address_twice
done

# The core has the addresses of before. Of a pod that is deleted there the garbage collection frees them.
step "the core frees an address of a pod that runs"
gone=$(kubectl get pod -l app=ipam-4 --field-selector spec.nodeName=edge-2 -o 'jsonpath={.items[0].metadata.name}')
on_edge2 recorded | grep -q " $gone\$" || fail "the core has no address of $gone"
kubectl delete pod "$gone" --force --grace-period=0
freed() { ! on_edge2 recorded | grep " $gone\$"; }
wait_for 300 freed
on_edge2 given | grep -q " $gone\$" || fail "$gone does not run any more"

step "reconnect"
docker unpause "$gateway" >/dev/null
wait_for 180 kubectl wait --for=condition=EdgeConnected node/edge-1 node/edge-2 --timeout=5s
wait_for 60 agrees "$here_pods"
wait_for 90 on_edge2 agrees "$there_pods" # which has stopped the deleted pod by then
no_address_twice
online edge-1
online edge-2
wait_for 60 delivered True
wait_for 60 on_edge2 delivered True
wait_for 120 get_web
kubectl delete pod -l ipam=test --timeout=120s
rolled_out
wait_for 60 agrees "$here_pods"
wait_for 60 on_edge2 agrees "$there_pods"
no_address_twice

# kube-controllers take an address for unused if the pod has none in its status, and another sandbox in its annotation,
# which is not delivered. So the status has to come before leakGracePeriod is over.
step "a pod from just before an outage gets another sandbox in it"
fresh() { kubectl get pod fresh -o "jsonpath={$1}"; }
container_id='.metadata.annotations.cni\.projectcalico\.org/containerID'
# caught: the outage began when the core had the pod's sandbox, but not its address.
caught() {
    kubectl apply -f - <<'END'
apiVersion: v1
kind: Pod
metadata: {name: fresh, labels: {ipam: test}}
spec:
  nodeSelector: {kubernetes.io/hostname: edge-2}
  tolerations: [{key: node-role.kubernetes.io/edge, operator: Exists}]
  terminationGracePeriodSeconds: 1
  containers: [{name: fresh, image: "docker.io/library/nginx:1.31-alpine"}]
END
    tries=0
    until [ -n "$(fresh "$container_id")" ]; do
        tries=$((tries + 1)) && [ "$tries" -lt 300 ] || fail "the pod gets no sandbox"
    done
    start_outage
    [ -z "$(fresh .status.podIP)" ]
}
n=0
until caught; do
    n=$((n + 1)) && [ "$n" -lt 10 ] || fail "its address was always there first"
    end_outage edge-2
    kubectl delete pod fresh
done
sandbox=$(fresh "$container_id")
on_edge2 new_sandboxes
wait_for 120 on_edge2 has_pods $((there_pods + 1))
address=$(on_edge2 given | sed -n 's/ fresh$//p')
end_outage edge-2
wait_for 60 on_edge2 agrees $((there_pods + 1))
[ "$(fresh "$container_id")" = "$sandbox" ] || fail "the annotation was delivered: this tests nothing"
n=0
while [ "$n" -lt 30 ]; do # longer than leakGracePeriod
    on_edge2 recorded | grep -qxF "$address fresh" || fail "the core has freed $address of a pod that runs"
    n=$((n + 1))
    sleep 5
done
[ "$(fresh .status.podIP)" = "$address" ] || fail "the core has another address of the pod than $address"
no_address_twice
kubectl delete pod fresh
wait_for 60 on_edge2 agrees "$there_pods"

step "a node's block goes to another node during an outage"
block=$(on_edge2 blocks)
start_outage
on_edge2 new_sandboxes
wait_for 120 on_edge2 has_pods "$there_pods"
affinity=$(ipam_objects blockaffinities | jq -r '.items[] | select(.spec.node == "edge-2") | .metadata.name')
kubectl get "blockaffinity.crd.projectcalico.org/$affinity" -o json |
    jq --arg node "$core" --arg name "$core-$block" '.metadata = {name: $name} | .spec.node = $node' >"$work/affinity.json"
kubectl delete "blockaffinity.crd.projectcalico.org/$affinity"
kubectl create -f "$work/affinity.json"
kubectl patch "ipamblock.crd.projectcalico.org/$block" --type merge -p "{\"spec\": {\"affinity\": \"host:$core\"}}"
allocated() { kubectl get "ipamblock.crd.projectcalico.org/$block" -o json | jq -c '[.spec.affinity, .spec.allocations]'; }
allocated >"$work/allocated"
end_outage edge-2
not_delivered "$block"
allocated | diff "$work/allocated" - || fail "the node wrote a block that is another's now"
delivered True || fail "the condition of edge-1 is not True"
kubectl delete pod -l ipam=test --field-selector spec.nodeName=edge-2 --timeout=180s
rolled_out
cleared
wait_for 60 on_edge2 has_block
[ "$(on_edge2 blocks)" != "$block" ] || fail "edge-2 has the block of another node"
# What the node freed there was not delivered: that is left to the garbage collection.
wait_for 300 on_edge2 agrees "$there_pods"
no_address_twice

step "an outage right after the first pod of a pool, which has claimed a block"
kubectl apply -f - <<END
apiVersion: crd.projectcalico.org/v1
kind: IPPool
metadata: {name: second}
spec: {cidr: 10.51.0.0/24, blockSize: 29, vxlanMode: Always, natOutgoing: true, assignmentMode: Manual} # only for pods that name it
END
grace() {
    kubectl patch kubecontrollersconfigurations.crd.projectcalico.org default --type merge \
        -p "{\"spec\": {\"controllers\": {\"node\": {\"leakGracePeriod\": \"$1\"}}}}"
}
# second_pod <name>: a pod of that pool, which gets its sandbox once the file is there.
second_pod() {
    kubectl apply -f - <<END
apiVersion: v1
kind: Pod
metadata: {name: $1, annotations: {cni.projectcalico.org/ipv4pools: '["second"]'}}
spec:
  nodeSelector: {kubernetes.io/hostname: edge-2}
  tolerations: [{key: node-role.kubernetes.io/edge, operator: Exists}]
  terminationGracePeriodSeconds: 1
  containers: [{name: $1, image: "docker.io/library/nginx:1.31-alpine", volumeMounts: [{name: file, mountPath: /allowed}]}]
  volumes: [{name: file, hostPath: {type: File, path: /root/$1}}]
END
}
second_block() { on_edge2 blocks | grep '^10-51-'; }
no_second_block() { [ -z "$(second_block)" ]; }
allow() { on_edge2 on_edge touch "/root/$1"; }
second_empty() { [ -n "$(second_block)" ] && ! on_edge2 recorded | grep '^10[.]51[.]'; }
has_second() { on_edge2 given | grep "^10[.]51[.].* $1\$"; }
second_pod early
sleep 20 # the kubelet and the node's cache have it
allow first
second_pod first
kubectl wait --for=condition=Ready pod/first --timeout=120s
block=$(second_block)
start_outage
allow early
wait_for 300 has_second early
end_outage edge-2
wait_for 60 on_edge2 agrees $((there_pods + 2))
[ "$(second_block)" = "$block" ] || fail "edge-2 has another block than $block"
no_address_twice

# kube-controllers takes a block that is empty on the core from a node with two, after leakGracePeriod.
step "a second block, which gets used only during an outage"
grace 720h
kubectl delete pod first early
wait_for 60 second_empty
second_pod second
sleep 20 # the kubelet and the node's cache have it
start_outage
allow second
wait_for 300 has_second second
sleep 90 # longer than the period of before
end_outage edge-2
wait_for 60 on_edge2 agrees $((there_pods + 1))
[ "$(second_block)" = "$block" ] || fail "edge-2 has lost $block"
on_edge2 delivered True || fail "something was not delivered"
no_address_twice

step "a second block that the core takes during an outage"
kubectl delete pod second
wait_for 60 second_empty
second_pod third
sleep 20
start_outage
grace 20s
wait_for 300 no_second_block
allow third
wait_for 300 has_second third
end_outage edge-2
not_delivered "$block"
no_second_block || fail "the node has made the block again"
kubectl delete pod third
grace 1m
cleared
wait_for 300 on_edge2 agrees "$there_pods"

# The hub refuses a node whose Node was deleted: it delivers nothing, and joins again as a new one.
step "a Node is deleted during an outage"
start_outage
on_edge2 new_sandboxes
kubectl delete node edge-2
no_block() { [ -z "$(on_edge2 blocks)" ] && [ -z "$(on_edge2 recorded)" ]; }
wait_for 400 no_block
end_outage edge-1
wait_for 60 agrees "$here_pods"
sleep 60
no_block || fail "a node without a Node has written its block"
on_edge2 on_edge sh /root/join/join.sh reset

step "it joins again, without a podCIDR"
here_range=$(pod_range edge-1)
[ -n "$here_range" ] || fail "edge-1 has no podCIDR: this tests less"
hub_argument --pod-cidrs=none
no_core_cidrs
kubectl -n 2k8s-edge rollout status daemonset/2k8s-hub --timeout=180s
online edge-1
join_node "$edge-2" edge-2 "$labels"
not_pending() {
    taints=$(kubectl get node edge-2 -o 'jsonpath={.spec.taints[*].key}') || return 1
    case $taints in *pod-cidr-pending*) return 1 ;; esac
}
wait_for 10 not_pending
for ds in calico-edge kube-proxy-edge coredns-edge; do kubectl -n kube-system rollout status "daemonset/$ds" --timeout=300s; done
rolled_out
wait_for 300 on_edge2 agrees "$there_pods"
wait_for 60 agrees "$here_pods"
no_address_twice
if on_edge2 delivered False; then fail "a node that has joined again reports what was before"; fi
[ -z "$(pod_range edge-2)" ] || fail "edge-2 has the podCIDR $(pod_range edge-2)"
[ "$(pod_range edge-1)" = "$here_range" ] || fail "edge-1 has another podCIDR than $here_range"

kubectl create service clusterip ipam-1 --tcp=80:80
kubectl patch service ipam-1 -p '{"spec": {"internalTrafficPolicy": "Local"}}'
service_ip=$(kubectl get service ipam-1 -o 'jsonpath={.spec.clusterIP}')
# local_service: a pod reaches kubernetes.default, and a Service whose pod is on its own node and sees the first one's address.
local_service() {
    from=$(given | sed -n 's/ ipam-2-.*//p')
    [ -n "$from" ] || return 1
    on_edge crictl exec "$(container ipam-2)" curl -fsS -m 5 -o /dev/null "http://$service_ip/" || return 1
    on_edge crictl logs --tail 5 "$(container ipam-1)" 2>&1 | grep "^$from - " || return 1
    # shellcheck disable=SC2016 # for the shell there
    on_edge crictl exec "$(container ipam-2)" sh -c 'd=/var/run/secrets/kubernetes.io/serviceaccount
        curl -fsS -m 5 --cacert $d/ca.crt -H "Authorization: Bearer $(cat $d/token)" https://kubernetes.default.svc.cluster.local/version'
}
wait_for 120 local_service
wait_for 120 on_edge2 local_service

step "its host restarts during an outage"
start_outage
on_edge2 restart_host calico-node kube-proxy ipam-1 ipam-2 ipam-3 ipam-4
wait_for 120 on_edge2 has_pods "$there_pods"
wait_for 120 on_edge2 local_service
end_outage edge-2
wait_for 90 on_edge2 agrees "$there_pods"
no_address_twice
events=$(kubectl get events -A) # the hub writes them once a node is a minute old
case $events in *NoPodCIDR*) fail "an event about a podCIDR that is not needed" ;; esac

step "the hub takes over the pool of a Site"
kubectl apply -f dist/2k8s-edge-calico.yaml
pool() { kubectl get "ippool.crd.projectcalico.org/$1" -o "jsonpath={$2}"; }
site() { kubectl get site "$1" -o "jsonpath={$2}"; }
kubectl patch ippool.crd.projectcalico.org pods --type merge -p "{\"spec\": {\"nodeSelector\": \"topology.2you.io/site == 'site-1'\"}}"
kubectl patch site site-1 --type merge -p '{"spec": {"podCIDR": "10.50.0.0/16", "nodeCIDRMaskSize": 25}}'
kubectl apply -f - <<'END'
apiVersion: v1
kind: ConfigMap
metadata: {name: site-settings, namespace: 2k8s-edge}
data:
  sites: |
    pools: calico
    podCIDR: 10.50.0.0/15
    ipPool: {vxlanMode: Always, natOutgoing: true}
END
taken_over() { [ "$(site site-1 '.status.ipPool} {.status.podCIDR')" = "pods 10.50.0.0/16" ]; }
wait_for 60 taken_over
kubectl wait --for=condition=Ready site/site-1 --timeout=10s
kubectl patch ippool.crd.projectcalico.org pods --type merge -p '{"spec": {"vxlanMode": "Never"}}'
put_back() { [ "$(pool pods .spec.vxlanMode)" = Always ]; }
wait_for 60 put_back
agrees "$here_pods" || fail "edge-1 has other addresses"
on_edge2 agrees "$there_pods" || fail "edge-2 has other addresses"

# calico-node starts there while no pool is for the node, and has to see the one that comes.
step "a node waits for its Site, and gets addresses of the pool that the hub makes"
kubectl delete node edge-2
on_edge2 on_edge sh /root/join/join.sh reset
join_node "$edge-2" edge-2 "$(site_labels site-2)"
waited() { kubectl get events -A --field-selector reason=SiteNotReady,involvedObject.name=edge-2 -o name | grep -q .; }
wait_for 120 waited
! not_pending || fail "edge-2 does not wait for its Site"
printf 'apiVersion: edge.2you.io/v1alpha1\nkind: Site\nmetadata: {name: site-2}\n' | kubectl apply -f -
kubectl wait --for=condition=Ready site/site-2 --timeout=30s
[ "$(pool site-2 .spec.cidr)" = 10.51.16.0/20 ] || fail "site-2 has the range $(pool site-2 .spec.cidr)" # after the pool second
wait_for 10 not_pending
rolled_out
wait_for 300 on_edge2 agrees "$there_pods"
in_site_2() { on_edge2 given >"$work/site-2" && [ -s "$work/site-2" ] && ! grep -vE '^10[.]51[.](1[6-9]|2[0-9]|3[01])[.]' "$work/site-2"; }
in_site_2 || fail "a pod on edge-2 has an address of another site"
no_address_twice
other_web=$(on_edge2 given | sed -n 's/ ipam-1-.*//p')
wait_for 60 reaches_other
start_outage
on_edge2 restart_host calico-node kube-proxy ipam-1 ipam-2 ipam-3 ipam-4
wait_for 120 on_edge2 has_pods "$there_pods"
in_site_2 || fail "a pod on edge-2 has an address of another site since its host has restarted"
end_outage edge-2
wait_for 90 on_edge2 agrees "$there_pods"

step "a Site goes after its node, with its pool"
kubectl delete site site-2 --wait=false
names_node() { site site-2 '.status.conditions[?(@.type=="Ready")].message' | grep -q edge-2; }
wait_for 60 names_node
[ "$(pool site-2 .spec.disabled)" != true ] || fail "the pool is disabled while a node is in the site"
kubectl delete node edge-2
wait_for 600 kubectl wait --for=delete site/site-2 --timeout=5s
! pool site-2 .metadata.name || fail "the pool of site-2 is still there"
[ "$(pool second .spec.cidr)" = 10.51.0.0/24 ] || fail "the pool of nobody has changed"
agrees "$here_pods" || fail "edge-1 has other addresses"
echo "=== passed: Calico's IPAM"
