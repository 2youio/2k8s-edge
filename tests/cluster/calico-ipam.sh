# shellcheck shell=sh disable=SC2154,SC2030,SC2031 # the variables are run.sh's, and changed for one command
# Read by calico.sh, once Calico is there: the pods of two edge nodes have addresses of Calico's own IPAM, also those
# that start during an outage. No two may have the same, and after it the core has what the nodes have given.

# on_other <command>... runs one of these functions for the second edge node.
on_other() { (edge=$edge-2 node=edge-2 && "$@"); }
node='edge-1'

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
    twice=$({ given && on_other given; } | cut -d' ' -f1 | sort | uniq -d)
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
    # shellcheck disable=SC2016 # for the shell there
    on_edge sh -c 'crictl stopp $(crictl pods -q --state ready --label ipam=test)' >/dev/null
}
web_on() { kubectl get pod -l app=ipam-1 --field-selector "spec.nodeName=$1" -o 'jsonpath={.items[0].status.podIP}'; }
# reaches_other: a pod on edge-1 reaches one on edge-2.
reaches_other() { on_edge crictl exec "$(container client)" curl -fsS -m 5 -o /dev/null "http://$other_web/"; }
online() {
    wait_for 180 kubectl wait --for=condition=EdgeConnected "node/$1" --timeout=5s
    wait_for 180 kubectl wait --for=condition=Ready "node/$1" --timeout=5s
}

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
for n in 1 2 3 4; do kubectl rollout status "daemonset/ipam-$n" --timeout=180s; done
here_pods=$(given | wc -l) # with those of workload.yaml
there_pods=$(on_other given | wc -l)
[ "$here_pods" -ge 8 ] && [ "$there_pods" -ge 4 ] || fail "$here_pods and $there_pods pods have an address"
wait_for 60 agrees "$here_pods"
wait_for 60 on_other agrees "$there_pods"
has_block || fail "edge-1 has the blocks $(blocks)"
on_other has_block || fail "edge-2 has the blocks $(on_other blocks)"
no_address_twice
other_web=$(web_on edge-2)
wait_for 60 reaches_other

step "an outage: one host restarts, on the other all pods get new sandboxes"
docker pause "$gateway" >/dev/null
wait_for 180 offline_web
containers >"$work/before"
docker restart "$edge" >/dev/null
sleep 10 # for cgroup.service
wait_for 300 started_again calico-node web client ipam-1 ipam-2 ipam-3 ipam-4
on_other containers >"$work/before"
on_other new_sandboxes
wait_for 180 on_other started_again ipam-1 ipam-2 ipam-3 ipam-4
wait_for 120 has_pods "$here_pods"
wait_for 120 on_other has_pods "$there_pods"
no_address_twice
wait_for 120 offline_web
other_web=$(on_other given | sed -n 's/ ipam-1-.*//p')
wait_for 120 reaches_other
# Addresses given in the outage are freed in it, and given again.
for _ in 1 2 3; do
    containers >"$work/before"
    new_sandboxes
    wait_for 180 started_again ipam-1 ipam-2 ipam-3 ipam-4
    wait_for 120 has_pods "$here_pods"
    no_address_twice
done

# The core has the addresses of before. Of a pod that is deleted there the garbage collection frees them.
step "the core frees an address of a pod that runs"
gone=$(kubectl get pod -l app=ipam-4 --field-selector spec.nodeName=edge-2 -o 'jsonpath={.items[0].metadata.name}')
on_other recorded | grep -q " $gone\$" || fail "the core has no address of $gone"
kubectl delete pod "$gone" --force --grace-period=0
freed() { ! on_other recorded | grep " $gone\$"; }
wait_for 300 freed
on_other given | grep -q " $gone\$" || fail "$gone does not run any more"

step "reconnect"
docker unpause "$gateway" >/dev/null
wait_for 180 kubectl wait --for=condition=EdgeConnected node/edge-1 node/edge-2 --timeout=5s
wait_for 60 agrees "$here_pods"
wait_for 90 on_other agrees "$there_pods" # which has stopped the deleted pod by then
no_address_twice
online edge-1
online edge-2
wait_for 60 delivered True
wait_for 60 on_other delivered True
wait_for 120 get_web
kubectl delete pod -l ipam=test --timeout=120s
for n in 1 2 3 4; do kubectl rollout status "daemonset/ipam-$n" --timeout=180s; done
wait_for 60 agrees "$here_pods"
wait_for 60 on_other agrees "$there_pods"
no_address_twice

step "a node's block goes to another node during an outage"
block=$(on_other blocks)
docker pause "$gateway" >/dev/null
sleep 30 # until it is noticed
on_other containers >"$work/before"
on_other new_sandboxes
wait_for 180 on_other started_again ipam-1 ipam-2 ipam-3 ipam-4
wait_for 120 on_other has_pods "$there_pods"
affinity=$(ipam_objects blockaffinities | jq -r '.items[] | select(.spec.node == "edge-2") | .metadata.name')
kubectl get "blockaffinity.crd.projectcalico.org/$affinity" -o json |
    jq --arg node "$core" --arg name "$core-$block" '.metadata = {name: $name} | .spec.node = $node' >"$work/affinity.json"
kubectl delete "blockaffinity.crd.projectcalico.org/$affinity"
kubectl create -f "$work/affinity.json"
kubectl patch "ipamblock.crd.projectcalico.org/$block" --type merge -p "{\"spec\": {\"affinity\": \"host:$core\"}}"
allocated() { kubectl get "ipamblock.crd.projectcalico.org/$block" -o json | jq -c '[.spec.affinity, .spec.allocations]'; }
allocated >"$work/allocated"
docker unpause "$gateway" >/dev/null
online edge-2
wait_for 60 on_other delivered False
message=$(kubectl get node edge-2 -o 'jsonpath={.status.conditions[?(@.type=="EdgeLocalWritesDelivered")].message}')
echo "$message"
case $message in *"$block"*"restart the node's pods"*) ;; *) fail "the condition does not name $block, or not what to do" ;; esac
allocated | diff "$work/allocated" - || fail "the node wrote a block that is another's now"
delivered True || fail "the condition of edge-1 is not True"
kubectl delete pod -l ipam=test --field-selector spec.nodeName=edge-2 --timeout=180s
for n in 1 2 3 4; do kubectl rollout status "daemonset/ipam-$n" --timeout=180s; done
kubectl annotate --overwrite node edge-2 "$(echo "$message" | grep -o 'edge.2you.io/local-writes-cleared=[0-9]*')"
wait_for 60 on_other delivered True
wait_for 60 on_other has_block
[ "$(on_other blocks)" != "$block" ] || fail "edge-2 has the block of another node"
wait_for 60 on_other agrees "$there_pods"
no_address_twice

# kube-controllers takes a block that is empty on the core from a node with two, after leakGracePeriod.
step "a second block, which gets used only during an outage"
kubectl apply -f - <<END
apiVersion: crd.projectcalico.org/v1
kind: IPPool
metadata: {name: second}
spec: {cidr: 10.51.0.0/24, blockSize: 29, vxlanMode: Always, natOutgoing: true, nodeSelector: "!all()"}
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
second_block() { on_other blocks | grep '^10-51-'; }
no_second_block() { [ -z "$(second_block)" ]; }
allow() { on_other on_edge touch "/root/$1"; }
second_empty() { [ -n "$(second_block)" ] && ! on_other recorded | grep '^10[.]51[.]'; }
has_second() { on_other given | grep "^10[.]51[.].* $1\$"; }
grace 720h
allow first
second_pod first
kubectl wait --for=condition=Ready pod/first --timeout=120s
kubectl delete pod first
wait_for 60 second_empty
block=$(second_block)
second_pod second
sleep 20 # the kubelet and the node's cache have it
docker pause "$gateway" >/dev/null
sleep 30
allow second
wait_for 300 has_second second
sleep 90 # longer than the period of before
docker unpause "$gateway" >/dev/null
online edge-2
wait_for 60 on_other agrees $((there_pods + 1))
[ "$(second_block)" = "$block" ] || fail "edge-2 has lost $block"
on_other delivered True || fail "something was not delivered"
no_address_twice

step "a second block that the core takes during an outage"
kubectl delete pod second
wait_for 60 second_empty
second_pod third
sleep 20
docker pause "$gateway" >/dev/null
sleep 30
grace 20s
wait_for 300 no_second_block
allow third
wait_for 300 has_second third
docker unpause "$gateway" >/dev/null
online edge-2
wait_for 60 on_other delivered False
message=$(kubectl get node edge-2 -o 'jsonpath={.status.conditions[?(@.type=="EdgeLocalWritesDelivered")].message}')
echo "$message"
case $message in *"$block"*) ;; *) fail "the condition does not name $block" ;; esac
no_second_block || fail "the node has made the block again"
kubectl delete pod third
grace 1m
kubectl annotate --overwrite node edge-2 "$(echo "$message" | grep -o 'edge.2you.io/local-writes-cleared=[0-9]*')"
wait_for 60 on_other delivered True
wait_for 60 on_other agrees "$there_pods"

# The hub refuses a node whose Node was deleted: it delivers nothing, and joins again as a new one.
step "a Node is deleted during an outage"
docker pause "$gateway" >/dev/null
sleep 30
on_other containers >"$work/before"
on_other new_sandboxes
wait_for 180 on_other started_again ipam-1 ipam-2 ipam-3 ipam-4
kubectl delete node edge-2
no_block() { [ -z "$(on_other blocks)" ] && [ -z "$(on_other recorded)" ]; }
wait_for 400 no_block
docker unpause "$gateway" >/dev/null
online edge-1
wait_for 60 agrees "$here_pods"
sleep 60
no_block || fail "a node without a Node has written its block"
on_other on_edge sh /root/join/join.sh reset
join_node "$edge-2" edge-2 "$labels"
for ds in calico-edge kube-proxy-edge coredns-edge; do kubectl -n kube-system rollout status "daemonset/$ds" --timeout=300s; done
for n in 1 2 3 4; do kubectl rollout status "daemonset/ipam-$n" --timeout=180s; done
wait_for 60 on_other agrees "$there_pods"
wait_for 60 agrees "$here_pods"
no_address_twice
if on_other delivered False; then fail "a node that has joined again reports what was before"; fi
echo "=== passed: Calico's IPAM"
