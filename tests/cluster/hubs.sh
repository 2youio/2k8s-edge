# shellcheck shell=sh disable=SC2154 # the variables are run.sh's
# Read by run.sh --with hubs: three control plane nodes with a hub each, behind one address. $cores are
# their containers.

# shellcheck source=/dev/null
. "$here/metrics-server.sh"

metrics() { docker exec "$1" curl -fsS -m 5 http://127.0.0.1:10445/metrics; }
collect_more() {
    for host in $cores; do save "$host-metrics" metrics "$host"; done
}

# metric <host> <series> is its value in this host's hub, 0 without one.
metric() { metrics "$1" | awk -v series="$2" '$1 == series { v = $2 } END { print v + 0 }'; }
# holder <node> is the host whose hub has the node's tunnel.
holder() {
    for at in $cores; do
        [ "$(metric "$at" "edge_hub_node_tunnel_up{node=\"$1\"}")" = 0 ] || {
            echo "$at"
            return
        }
    done
    return 1
}
has_tunnels() { holder edge-1 && { [ $# -eq 0 ] || holder "$1"; }; }
# knows_peers <number>: each hub does.
knows_peers() {
    for at in $cores; do
        [ "$(metric "$at" edge_hub_peers)" = "$1" ] || return 1
    done
}
# leads_another <host>: the controllers run on another host.
leads_another() {
    leading=$(kubectl -n 2k8s-edge get lease 2k8s-hub-controllers --request-timeout=10s -o 'jsonpath={.spec.holderIdentity}')
    leading=${leading%%_*}
    [ -n "$leading" ] && [ "$leading" != "$1" ]
}
# at_apiserver <host> <kubectl arguments>... asks the apiserver of this host, not the load balancer.
at_apiserver() {
    at=$1
    shift
    docker exec "$at" timeout 20 kubectl --kubeconfig /etc/kubernetes/admin.conf --server https://127.0.0.1:6443 "$@"
}
exec_from_each() {
    for from in $cores; do
        at_apiserver "$from" exec web -- true || return 1
    done
}
kill_hub() {
    # shellcheck disable=SC2016 # expanded on the host
    docker exec "$1" sh -c 'crictl stop --timeout 0 "$(crictl ps -q --name "^2k8s-hub\$")"'
}

# tunnel_log <container> <time>: "up" and "down" of the edge's tunnel since then, each with its time.
tunnel_log() {
    journal=$(docker exec "$1" journalctl --no-pager -o short-unix -u 2k8s-kube-api.service --since "@$2") || return 1
    printf '%s\n' "$journal" | sed -nE 's/^([0-9.]+) .*"msg":"tunnel (up|down)".*/\1 \2/p'
}
is_back() { tunnel_log "$1" "$2" | grep -q up; }
# back_within <seconds> <container> <time>: the edge got a tunnel again so soon after that time.
back_within() {
    wait_for "$(($1 + 60))" is_back "$2" "$3"
    took=$(tunnel_log "$2" "$3" | awk -v since="$3" '$2 == "up" { print int($1 - since + 1); exit }')
    echo "$2 had a tunnel again within $took s"
    [ "$took" -le "$1" ] || fail "$2 was without a tunnel for $took s, more than $1"
    [ "$took" -lt 30 ] || soon=
}
# longest_gap <container> <time> is the longest time without a tunnel since then, in seconds.
longest_gap() {
    tunnel_log "$1" "$2" | awk -v now="$(date +%s)" '
        $2 == "down" && !since { since = $1 }
        $2 == "up" { if (since && $1 - since > most) most = $1 - since; since = 0 }
        END { if (since && now - since > most) most = now - since; print int(most + 1) }'
}

step "three hubs find each other"
wait_for 90 knows_peers 2
wait_for 60 leads_another ''

step "a stream from each control plane node reaches the edge, through a peer from two of them"
wait_for 60 has_tunnels
holding=$(holder edge-1)
pod_ip=$(kubectl get pod from-core -o 'jsonpath={.status.podIP}')
forwarded='edge_hub_peer_forwards_total{direction="out"}'
for host in $cores; do
    before=$(metric "$host" "$forwarded")
    at_apiserver "$host" exec web -- true
    # Not through the apiserver's proxy, which may use a connection again.
    docker exec "$host" curl -fsS -m 5 "http://$pod_ip/" | grep -q 'hello from the edge' || fail "$host does not reach a pod on the edge"
    after=$(metric "$host" "$forwarded")
    echo "$host: $((after - before)) streams through a peer"
    if [ "$host" = "$holding" ]; then
        [ "$after" -eq "$before" ] || fail "the hub on $host has the tunnel, and goes through a peer"
    else
        [ "$after" -ge $((before + 2)) ] || fail "the hub on $host does not go through its peer"
    fi
done

step "the hub that leads the controllers is killed"
wait_for 60 leads_another ''
was=$leading
kill_hub "$was"
wait_for 45 leads_another "$was"
echo "the controllers have moved from $was to $leading"
wait_for 60 exec_from_each
start_host "$edge-2" edge-2
join_node "$edge-2" edge-2 "$labels" # the new leader approves its certificates
wait_for 90 site_status site-1 2

step "the hub that has the tunnel of edge-1 is killed"
wait_for 60 has_tunnels edge-2
for try in 1 2 3 4; do # another hub than edge-1's: the gateway takes them in turn
    [ "$(holder edge-1)" = "$(holder edge-2)" ] || break
    [ "$try" -lt 4 ] || fail "both edges stay on one hub"
    docker exec "$edge-2" systemctl restart 2k8s-kube-api.service
    sleep 3
    wait_for 60 has_tunnels edge-2
done
wait_for 60 kubectl wait --for=condition=EdgeConnected node/edge-1 node/edge-2 --timeout=5s
written() { kubectl get nodes edge-1 edge-2 -o 'jsonpath={range .items[*]}{.status.conditions[?(@.type=="EdgeConnected")]}{end}'; }
conditions=$(written)
soon=yes # no edge was without a tunnel for 30 s
sleep 1 # what was logged before does not count
since=$(date +%s)
kill_hub "$(holder edge-1)"
back_within 40 "$edge" "$since"
wait_for 60 exec_from_each
wait_for 60 in_cluster_user
lost=$(tunnel_log "$edge-2" "$since")
[ -z "$lost" ] || fail "edge-2, on another hub, lost its tunnel too"

step "a rolling upgrade of the hubs"
since=$(date +%s)
# With it the hubs get the proxy for metrics-server, and certificates for their hosts' addresses.
names=$gateway
for host in $cores; do names=$names,$(address "$host"); done
kubectl -n 2k8s-edge patch configmap 2k8s-hub-settings -p "{\"data\": {\"tunnel-names\": \"$names\"}}"
kubectl -n 2k8s-edge patch daemonset 2k8s-hub --type=json -p '[
    {"op": "add", "path": "/spec/template/spec/containers/0/args/-", "value": "--kubelet-proxy-listen=:10448"},
    {"op": "add", "path": "/spec/template/spec/containers/0/args/-", "value": "--kubelet-proxy-user=metrics-server"}]'
kubectl -n 2k8s-edge rollout status daemonset/2k8s-hub --timeout=600s
wait_for 60 has_tunnels edge-2
for host in "$edge" "$edge-2"; do
    is_back "$host" "$since" || fail "$host kept its tunnel though each hub was replaced"
    gap=$(longest_gap "$host" "$since")
    echo "$host was without a tunnel for $gap s at most"
    [ "$gap" -le 60 ] || fail "$host was without a tunnel for $gap s"
    [ "$gap" -lt 30 ] || soon=
done
wait_for 60 knows_peers 2
wait_for 60 exec_from_each
wait_for 60 in_cluster_user
wait_for 90 leads_another ''
sleep 35 # a state is written once it has held for 30 s
[ -z "$soon" ] || [ "$(written)" = "$conditions" ] || fail "EdgeConnected was written though the edges were soon back: $conditions became $(written)"

step "kubectl top, with metrics-server in a pod and through the hubs' proxy"
for host in $cores; do # no CNI connects the pods of the core here
    for other in $cores; do
        [ "$other" = "$host" ] || docker exec "$other" ip route replace "$(pod_range "$host")" via "$(address "$host")"
    done
done
openssl req -newkey rsa:2048 -nodes -subj /CN=metrics-server -keyout "$work/proxy.key" -out "$work/proxy.csr" 2>"$work/openssl" ||
    fail "openssl: $(cat "$work/openssl")"
kubectl apply -f - <<END
apiVersion: certificates.k8s.io/v1
kind: CertificateSigningRequest
metadata: {name: metrics-server}
spec:
  signerName: kubernetes.io/kube-apiserver-client
  usages: [client auth]
  request: $(base64 <"$work/proxy.csr" | tr -d '\n')
END
kubectl certificate approve metrics-server
signed() { kubectl get csr metrics-server -o 'jsonpath={.status.certificate}' | base64 -d >"$work/proxy.crt" && [ -s "$work/proxy.crt" ]; }
wait_for 60 signed
cat "$work/join/cluster-ca.crt" "$work/join/hub-ca.crt" >"$work/proxy-ca.crt"
kubectl -n kube-system create secret generic metrics-server --from-file=tls.crt="$work/proxy.crt" \
    --from-file=tls.key="$work/proxy.key" --from-file=ca.crt="$work/proxy-ca.crt"
# The kubelets take the certificate too, and so another user than the ServiceAccount.
kubectl create clusterrolebinding metrics-server-certificate --clusterrole=system:metrics-server --user=metrics-server
# shellcheck disable=SC2016 # expanded by Kubernetes
metrics_server '{op: replace, path: /spec/template/spec/containers/0/args/2, value: --kubelet-preferred-address-types=Hostname}' \
    '{op: add, path: /spec/template/spec/containers/0/args/-, value: --kubelet-certificate-authority=/proxy/ca.crt}' \
    '{op: add, path: /spec/template/spec/containers/0/args/-, value: --kubelet-client-certificate=/proxy/tls.crt}' \
    '{op: add, path: /spec/template/spec/containers/0/args/-, value: --kubelet-client-key=/proxy/tls.key}' \
    '{op: add, path: /spec/template/spec/volumes/-, value: {name: proxy, secret: {secretName: metrics-server}}}' \
    '{op: add, path: /spec/template/spec/containers/0/volumeMounts/-, value: {name: proxy, mountPath: /proxy, readOnly: true}}' \
    '{op: add, path: /spec/template/spec/containers/0/env, value: [
          {name: HOST, valueFrom: {fieldRef: {fieldPath: status.hostIP}}},
          {name: HTTPS_PROXY, value: "https://$(HOST):10448"},
          {name: NO_PROXY, value: $(KUBERNETES_SERVICE_HOST)}]}'
wait_for 180 tops edge-1 web
wait_for 60 tops edge-2
proxied=0 # only the proxy dials kubelets of the core; no CA has signed their certificates here
for host in $cores; do
    proxied=$((proxied + $(metric "$host" 'edge_hub_kubelet_connects_total{result="ok",target="direct"}')))
done
[ "$proxied" -gt 0 ] || fail "metrics-server did not go through the hubs"
no_metrics_server

step "a control plane node is down"
down=$(holder edge-1)
other=$(holder edge-2)
since=$(date +%s)
docker kill "$down" >/dev/null
left=
for host in $cores; do
    [ "$host" = "$down" ] || left="$left $host"
done
cores=$left
back_within 120 "$edge" "$since"
[ "$other" != "$down" ] || back_within 120 "$edge-2" "$since"
wait_for 60 has_tunnels edge-2
wait_for 120 exec_from_each
for host in $cores; do
    wait_for 60 at_apiserver "$host" get --raw /api/v1/nodes/edge-2/proxy/healthz
done
wait_for 60 leads_another "$down"
wait_for 60 in_cluster_user
echo "=== passed: several hubs"
