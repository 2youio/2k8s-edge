# shellcheck shell=sh disable=SC2154 # the variables are run.sh's
# Read by run.sh --with containerd: two more edge nodes, with containerd 1.7 and 2.2 of their own, get 2.3 and
# another runc, go back, and get them again. The target is written into the Nodes, as whoever upgrades them does.

# shellcheck source=/dev/null
. "$here/releases.sh"

[ "$arch" = amd64 ] || fail "this test has the sums for amd64 only"
lts=1.7.36 lts_sum=21862bcd43b4cd583f1b4e96005f6d8e12cf91d0b44780c98624ec46131ecf36 # the static archives, for any host
minor=2.2.2 minor_sum=5db46232ce716f85bf1e71497a9038c87e63030574bf03f9d09557802188ad27
runc=1.3.6 runc_sum=3f3921dbbee7723e9868f97e88e51ffc910206e3ba55646e74d93d24ea76023c
new=2.3.8 new_sum=71ff9e76ddf3091f3e8a19dac67a13ebdaa2c3c6d1202b582d30321208fe6597 # the one that hack/runtime.sh takes
new_runc=1.5.3 new_runc_sum=50dcc0b257d724fe07f3852c2dda52340223f038227c7572644eec870741223e
no_start=2.3.7 bad_runc=1.5.2 # made here, and good for nothing
busybox=docker.io/library/busybox:1.37

fetch() { # <url> <sum> <file>
    curl -fsSL --proto '=https' --retry 5 -o "$3" "$1"
    echo "$2  $3" | sha256sum -c - >/dev/null
}
fetch_containerd() { # <name>-<version> <sum> <file>
    fetch "https://github.com/containerd/containerd/releases/download/v${1##*-}/$1-linux-$arch.tar.gz" "$2" "$3"
}
fetch_runc() { fetch "https://github.com/opencontainers/runc/releases/download/v$1/runc.$arch" "$2" "$3"; }

host_of() { echo "$name-edge${1#edge}" | sed 's/-1$//'; }
on() { # <node> <command>...
    host=$(host_of "$1")
    shift
    docker exec "$host" "$@"
}

step "releases of containerd and runc, two of them broken"
fetch_containerd "containerd-static-$lts" $lts_sum "$work/lts.tar.gz"
fetch_containerd "containerd-static-$minor" $minor_sum "$work/minor.tar.gz"
fetch_containerd "containerd-$new" $new_sum "$work/new.tar.gz"
fetch_runc $runc $runc_sum "$work/runc"
fetch_runc $new_runc $new_runc_sum "$work/new-runc"
mkdir -p "$work/no-start/bin"
# It reads the config, which the agent tries first, and does not start.
# shellcheck disable=SC2016 # for the shell of the host
printf '#!/bin/sh\ncase "$*" in *"config dump") exec /usr/local/bin/containerd "$@" ;; esac\necho no such thing >&2\nexit 1\n' >"$work/no-start/bin/containerd"
cp "$work/no-start/bin/containerd" "$work/no-start/bin/ctr"
cp "$work/no-start/bin/containerd" "$work/no-start/bin/containerd-shim-runc-v2"
chmod 755 "$work/no-start/bin/"*
tar -czf "$work/no-start.tar.gz" -C "$work/no-start" bin
printf '#!/bin/sh\necho this runc is bad >&2\nexit 1\n' >"$work/bad-runc"
{
    add_release "containerd-$new" "containerd-$new" "$work/new.tar.gz" .tar.gz
    add_release "containerd-$no_start" "containerd-$no_start" "$work/no-start.tar.gz" .tar.gz
    add_release "runc-$new_runc" "runc-$new_runc" "$work/new-runc"
    add_release "runc-$bad_runc" "runc-$bad_runc" "$work/bad-runc"
    # upgrade-node.sh wants them in the build; the nodes have both already.
    add_current
} >"$work/sums"
kubectl -n 2k8s-edge create configmap edge-artifacts --from-file=test="$work/sums"

step "nodes with containerd $lts and $minor"
# own_containerd <node> <archive> <version>: the host's own is this one, with nothing of the one before.
own_containerd() {
    docker cp -q "$2" "$(host_of "$1"):/root/containerd.tar.gz"
    docker cp -q "$work/runc" "$(host_of "$1"):/root/runc"
    # Without the spec of kind, which is not for these versions.
    # shellcheck disable=SC2016 # for the shell of the host
    on "$1" sh -c 'set -e
        systemctl stop containerd
        rm -rf /var/lib/containerd/* /run/containerd/* /usr/local/bin/containerd* /usr/local/bin/ctr "$(command -v runc)"
        tar -xzf /root/containerd.tar.gz -C /usr/local
        install -o root -g root -m 755 /root/runc /usr/local/bin/runc
        chown -R root:root /usr/local/bin
        rm /root/containerd.tar.gz /root/runc
        sed -i /base_runtime_spec/d /etc/containerd/config.toml
        systemctl start containerd
        df -h /opt'
    wait_for 60 runs_version "$1" "$3"
}
runs_version() { on "$1" crictl version | grep -q "RuntimeVersion: *v$2\$"; }
start_host "$edge-2" edge-2
start_host "$edge-3" edge-3
own_containerd edge-2 "$work/lts.tar.gz" $lts
own_containerd edge-3 "$work/minor.tar.gz" $minor
serve_releases "$edge" "$edge-2" "$edge-3"
kubectl -n 2k8s-edge patch configmap node-settings --type merge -p "{\"data\":{\"releases-url\":\"$releases_url\"}}"
join_node "$edge-2" edge-2 "$labels"
join_node "$edge-3" edge-3 "$labels"
has_releases() { on "$1" grep -qxF "RELEASES_URL=$releases_url" /opt/2k8s-edge/etc/node.env; }
both="edge-2 edge-3"
for n in $both; do wait_for 360 has_releases "$n"; done
kubectl wait --for=condition=EdgeSoftwareCurrent node/edge-2 node/edge-3 --timeout=180s

# stays keeps its containers; moves gets a new pod now and then.
for ds in stays moves; do
    kubectl apply -f - <<END
apiVersion: apps/v1
kind: DaemonSet
metadata: {name: $ds}
spec:
  selector: {matchLabels: {app: $ds}}
  template:
    metadata: {labels: {app: $ds}}
    spec:
      affinity: {nodeAffinity: {requiredDuringSchedulingIgnoredDuringExecution: {nodeSelectorTerms: [
        {matchFields: [{key: metadata.name, operator: In, values: [edge-2]}]}, {matchFields: [{key: metadata.name, operator: In, values: [edge-3]}]}]}}}
      tolerations: [{key: node-role.kubernetes.io/edge, operator: Exists}]
      terminationGracePeriodSeconds: 1
      containers:
        - name: main
          image: $busybox
          command: [sh, -c, 'while :; do date +%s; sleep 1; done']
        - name: web
          image: $busybox
          command: [sh, -c, 'mkdir /www; echo $ds >/www/index.html; exec httpd -f -p 8080 -h /www']
END
done

well() {
    for n in $both; do
        wait_for 300 kubectl wait --for=condition=Ready "node/$n" --timeout=5s
        wait_for 120 kubectl wait --for=condition=EdgeConnected "node/$n" --timeout=5s
    done
    for ds in stays moves; do kubectl rollout status "daemonset/$ds" --timeout=300s; done
    for ds in cni-edge kube-proxy-edge coredns-edge; do
        kubectl -n kube-system rollout status "daemonset/$ds" --timeout=300s
    done
}
pod_on() { kubectl get pods -l "app=$2" --field-selector "spec.nodeName=$1" -o 'jsonpath={.items[0].metadata.name}'; }
is_fresh() { [ "$(kubectl logs "$1" -c main --tail=1)" -ge $(($(date +%s) - 5)) ]; }
answers() { # <node> <pod> <app>: the pod's network works
    on "$1" curl -fsS -m 5 "http://$(kubectl get pod "$2" -o 'jsonpath={.status.podIP}'):8080/" | grep -qx "$3"
}
works() {
    for n in $both; do
        for ds in stays moves; do
            p=$(pod_on "$n" "$ds")
            wait_for 60 kubectl exec "$p" -c main -- true
            wait_for 60 is_fresh "$p"
            wait_for 60 answers "$n" "$p" "$ds"
        done
    done
}
all_containers() { on "$1" crictl ps -q --no-trunc | sort; }
containers_of() { on "$1" crictl ps -q --no-trunc --label "io.kubernetes.pod.name=$2" | sort; }
remember() { for n in $both; do all_containers "$n" >"$work/before-$n"; done; }
# unchanged <node> [without <pod>]: it has the containers of before, once the kubelet had time to look at every pod.
unchanged() {
    [ -s "$work/before-$1" ] || fail "$1 had no containers"
    all_containers "$1" >"$work/after-$1"
    if [ "${2:-}" = without ]; then
        # What the pod has now is new, and what it had is gone.
        containers_of "$1" "$3" >"$work/new-$1"
        comm -23 "$work/after-$1" "$work/new-$1" >"$work/kept-$1"
        comm -23 "$work/before-$1" "$work/moved-$1" | diff - "$work/kept-$1" || fail "other containers of $1 have changed"
    else
        diff "$work/before-$1" "$work/after-$1" || fail "the containers of $1 have changed"
    fi
}
well
works

# target <node> <upgrade, or nothing> <containerd> <runc>
target() {
    kubectl annotate --overwrite node "$1" edge.2you.io/target-version="{\"upgrade\":\"$2\",\"build\":\"test\",\"kubelet\":\"$kubelet_version\",\"kubeApi\":\"$version\",\"containerd\":\"$3\",\"runc\":\"$4\"}"
}
annotation() { kubectl get node "$1" -o "jsonpath={.metadata.annotations.edge\.2you\.io/$2}"; }
condition() { kubectl get node "$1" -o "jsonpath={.status.conditions[?(@.type==\"EdgeSoftwareCurrent\")].$2}"; }
has_failed() { annotation "$1" failed-target | grep -F "\"upgrade\":\"$2\""; }
reports() { annotation "$1" version | grep -F "\"containerd\":\"$2\",\"runc\":\"$3\"" && [ "$(condition "$1" status)" = True ]; }
# fails <node> <upgrade> <reason> <text of the message>
fails() {
    wait_for 1200 has_failed "$1" "$2"
    message=$(condition "$1" message)
    echo "$1: $(condition "$1" reason): $message"
    [ "$(condition "$1" reason)" = "$3" ] || fail "$2 failed for another reason"
    case $message in *"$4"*) ;; *) fail "$2 failed otherwise" ;; esac
}
dropin=/etc/systemd/system/containerd.service.d/50-2k8s-edge.conf
is_own() { # <node> <version>: the host's own containerd runs, and nothing else is set up
    wait_for 60 runs_version "$1" "$2"
    ! on "$1" test -e "$dropin" || fail "$1 still has the drop-in"
}
runs_new() {
    wait_for 900 reports "$1" $new $new_runc
    runs_version "$1" $new || fail "$1 does not run containerd $new"
    file=$(containerd_file "$(host_of "$1")")
    [ "$file" = "/opt/2k8s-edge/containerd-$new/containerd" ] || fail "containerd of $1 is $file"
}

step "a containerd that others use too"
on edge-3 ctr -n other images pull "$busybox" >/dev/null
on edge-3 ctr -n other run -d "$busybox" theirs sleep 7200
remember
target edge-3 others $new $new_runc
fails edge-3 others Refused "in the namespace other"
on edge-3 ctr -n other task kill -s KILL theirs
gone() { on "$1" ctr -n other task delete "$2" || on "$1" ctr -n other container delete "$2"; }
wait_for 30 gone edge-3 theirs
is_own edge-3 $minor
unchanged edge-3

step "a containerd that does not start, and a runc that does not work"
target edge-2 no-start $no_start $new_runc
target edge-3 bad-runc $new $bad_runc
fails edge-2 no-start RolledBack "containerd $no_start"
fails edge-3 bad-runc RolledBack "it starts no pod"
is_own edge-2 $lts
is_own edge-3 $minor
well
sleep 40 # as long as keeps_containers in run.sh
for n in $both; do unchanged "$n"; done
works

step "from $lts and $minor to $new"
for n in $both; do target "$n" good $new $new_runc; done
for n in $both; do runs_new "$n"; done
well
sleep 40
for n in $both; do unchanged "$n"; done
works

step "back, with pods that $new has started"
kubectl delete pod -l app=moves
well
works
remember
for n in $both; do containers_of "$n" "$(pod_on "$n" moves)" >"$work/moved-$n"; done
for n in $both; do target "$n" '' host host; done
for n in $both; do wait_for 900 reports "$n" host host; done
is_own edge-2 $lts
is_own edge-3 $minor
# The agent must leave the shims of others alone, with a container and without.
for n in $both; do
    on "$n" ctr -n other images pull "$busybox" >/dev/null
    on "$n" ctr -n other run -d "$busybox" theirs sleep 7200
    on "$n" ctr -n other run -d "$busybox" ended true
done
well
sleep 40
unchanged edge-2 without "$(pod_on edge-2 moves)" # 1.7 starts again what 2.3 had started
unchanged edge-3
works

step "shims without a container"
# shims <node> prints each shim: its containerd namespace, its sandbox and the number of its children.
# shellcheck disable=SC2016 # for the shell of the host
shims() {
    on "$1" sh -c 'for p in $(pgrep -f "^[^ ]*containerd-shim-runc-v2 "); do
        set -- $(tr "\0" " " <"/proc/$p/cmdline")
        echo "$3 $5 $(pgrep -c -P "$p" .)"
    done'
}
no_idle_shims() {
    shims "$1" >"$work/shims-$1"
    cat "$work/shims-$1"
    grep -q '^k8s.io .* [1-9]' "$work/shims-$1" && ! grep '^k8s.io .* 0$' "$work/shims-$1"
}
ended_a_shim() { on "$1" journalctl --no-pager -u 2k8s-kube-api | grep -F 'ending a shim without a container'; }
remember
wait_for 300 ended_a_shim edge-2 # that of the pod which was started again
wait_for 420 no_idle_shims edge-2
no_idle_shims edge-3 || fail "edge-3 has shims without a container"
! ended_a_shim edge-3 || fail "the agent ended a shim of edge-3, which has lost no container"
for n in $both; do
    unchanged "$n"
    shims "$n" | grep '^other theirs [1-9]' || fail "$n has lost a container that is not of Kubernetes"
    shims "$n" | grep '^other ended 0' || fail "$n has lost a shim that is not of Kubernetes"
done
works
for n in $both; do
    on "$n" ctr -n other task kill -s KILL theirs
    for c in theirs ended; do
        wait_for 30 gone "$n" "$c"
    done
done

step "to $new again, with the power cut on one host as it switches"
remember
for n in $both; do target "$n" again $new $new_runc; done
switches() { on edge-3 test -e "$dropin"; }
wait_for 600 switches
docker kill "$edge-3" >/dev/null
docker start "$edge-3" >/dev/null
sleep 10 # for cgroup.service
for n in $both; do runs_new "$n"; done
well
sleep 40
unchanged edge-2
works

step "upgrade-node.sh: the host's own, one that does not start, and $new"
# upgrade <exit code> <containerd> <runc>
upgrade() {
    ends_with "$1" sh deploy/scripts/upgrade-node.sh --node edge-2 --build test --kubelet "$kubelet_version" --kube-api "$version" \
        --containerd "$2" --runc "$3" --drain --evict-daemonsets edge.2you.io/maintenance --settle 10s
}
upgrade 0 host host
is_own edge-2 $lts
upgrade 3 $no_start $new_runc
because '*RolledBack*'
is_own edge-2 $lts
upgrade 0 $new $new_runc
runs_new edge-2
well
works

step "the end of an edge node"
on edge-2 sh /root/join/join.sh reset
is_own edge-2 $lts
echo "=== passed: containerd $lts and $minor to $new, and back"
