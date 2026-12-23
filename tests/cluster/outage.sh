# shellcheck shell=sh disable=SC2154 # the variables are run.sh's
# Read by run.sh --with outage: an outage that is longer than the core waits before it evicts pods, and one in
# which the kubelet's certificate expires.

step "a Deployment that stays on a lost node, and one that does not"
# deployment <name> <label of its pods>
deployment() {
    kubectl apply -f - <<END
apiVersion: apps/v1
kind: Deployment
metadata: {name: $1}
spec:
  selector: {matchLabels: {app: $1}}
  template:
    metadata: {labels: {app: $1, $2}}
    spec:
      nodeSelector: {node-role.kubernetes.io/edge: ""}
      tolerations: [{key: node-role.kubernetes.io/edge, operator: Exists}]
      terminationGracePeriodSeconds: 1
      containers: [{name: $1, image: "$curl_image", command: [sleep, "86400"]}]
END
    kubectl rollout status "deployment/$1" --timeout=180s
}
deployment stays 'test: outage'
deployment leaves 'edge.2you.io/autonomy: "false"' # Kubernetes evicts its pod after 300 s
pods_by() { kubectl get pods -l "$1" --sort-by=.metadata.name -o "jsonpath={range .items[*]}{.metadata.name} $2{'\n'}{end}"; }
those_that_stay='app in (test,stays)'
seconds() { pods_by "$1" '{.spec.tolerations[?(@.key=="node.kubernetes.io/unreachable")].tolerationSeconds}'; }
no_limits() { tolerated=$(seconds "$those_that_stay") && [ -n "$tolerated" ] && ! echo "$tolerated" | grep ' [0-9]'; }
wait_for 60 no_limits
seconds app=leaves | grep -q ' 300$' || fail "the pod that is to be evicted tolerates a lost node for: $(seconds app=leaves)"
stay() { pods_by "$those_that_stay" '{.metadata.uid} {.status.containerStatuses[*].restartCount} {.metadata.deletionTimestamp}'; }
stay >"$work/stay"
[ "$(wc -l <"$work/stay")" -ge 6 ] || fail "too few pods: $(cat "$work/stay")"
containers >"$work/before" # what the edge's host has, and keeps
# nothing_changed: the pods that stay are those of before, with no container started again.
nothing_changed() {
    stay | diff "$work/stay" - || fail "the pods have changed"
    containers | diff "$work/before" - || fail "containers have changed on the edge"
}

# The shortest life that the cluster signs is 10 minutes; this one ends in the second outage.
step "a certificate of the kubelet that expires soon"
openssl req -new -newkey rsa:2048 -nodes -subj /O=system:nodes/CN=system:node:edge-1 -keyout "$work/node.key" -out "$work/node.csr" \
    2>"$work/openssl" || fail "openssl: $(cat "$work/openssl")"
kubectl create -f - <<END
apiVersion: certificates.k8s.io/v1
kind: CertificateSigningRequest
metadata: {name: expires-soon}
spec:
  signerName: kubernetes.io/kube-apiserver-client-kubelet
  expirationSeconds: 900
  usages: [digital signature, client auth]
  request: $(base64 <"$work/node.csr" | tr -d '\n')
END
kubectl certificate approve expires-soon
signed() { kubectl get csr expires-soon -o 'jsonpath={.status.certificate}' | base64 -d >"$work/node.crt" && [ -s "$work/node.crt" ]; }
wait_for 60 signed
expired() { ! openssl x509 -in "$work/node.crt" -noout -checkend 0; }
! expired || fail "the certificate has expired already"

step "a token that the node sees first during an outage"
docker pause "$gateway" >/dev/null
# status <token>: what the node's API answers to a read with it.
status() {
    # shellcheck disable=SC2016 # expanded on the edge
    printf %s "$1" | docker exec -i "$edge" sh -c 'curl -sS -m 20 -o /dev/null -w "%{http_code}" --cacert /root/api-ca.crt \
        -H "Authorization: Bearer $(cat)" https://127.0.0.1:10550/api/v1/namespaces/default/configmaps/test'
}
accepts() { [ "$(status "$1")" = 200 ]; }
new=$(kubectl create token reader)
wait_for 60 accepts "$new"

step "an outage long enough for an eviction"
wait_for 180 kubectl wait --for=condition=Ready=Unknown node/edge-1 --timeout=5s
evicted() { pods_by app=leaves '{.metadata.deletionTimestamp}' | grep ' [0-9]'; }
wait_for 480 evicted
sleep 20
nothing_changed
wait_for 60 offline_web

# connected: the tunnel is up, and what the core says of the node is current.
connected() {
    wait_for 180 kubectl wait --for=condition=EdgeConnected node/edge-1 --timeout=5s
    wait_for 180 kubectl wait --for=condition=Ready node/edge-1 --timeout=5s
    wait_for 120 kubectl wait --for=condition=Ready pod -l "$those_that_stay" --timeout=5s
    wait_for 60 kubectl exec web -- true
    wait_for 60 get_web
}
docker unpause "$gateway" >/dev/null
connected
kubectl rollout status deployment/leaves --timeout=180s
sleep 10 # for an eviction that comes late
stay | diff "$work/stay" - || fail "the reconnect has changed pods"
kubectl delete deployment/leaves --cascade=foreground --timeout=120s # the next outage would evict its pod too

step "the kubelet's certificate expires during an outage"
node_uid() { kubectl get node edge-1 -o 'jsonpath={.metadata.uid}'; }
node_was=$(node_uid)
docker pause "$gateway" >/dev/null
wait_for 60 accepts "$new"
cat "$work/node.crt" "$work/node.key" | docker exec -i "$edge" sh -c 'cd /var/lib/kubelet/pki && umask 077 &&
    cat >kubelet-client-expires-soon.pem && ln -sfn kubelet-client-expires-soon.pem kubelet-client-current.pem'
keeps_containers 2k8s-kube-api.service kubelet.service
wait_for 900 expired
says_expired() { on_edge curl -sk "https://127.0.0.1:10550/healthz?verbose" | grep 'expired at'; }
wait_for 30 says_expired
docker unpause "$gateway" >/dev/null
if kubectl wait --for=condition=EdgeConnected node/edge-1 --timeout=60s; then
    fail "the node has a tunnel with an expired certificate"
fi
wait_for 60 offline_web
containers | diff "$work/before" - || fail "containers have changed on the edge"

step "the node comes back with a new token"
join_node "$edge" edge-1 "$labels"
connected
[ "$(node_uid)" = "$node_was" ] || fail "edge-1 is another Node"
on_edge openssl x509 -in /var/lib/kubelet/pki/kubelet-client-current.pem -noout -checkend 86400 || fail "the kubelet has no new certificate"
sleep 40 # as long as keeps_containers
nothing_changed
echo "=== passed: long outages"
