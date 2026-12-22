#!/bin/sh
# Switches this host from KubeEdge's edgecore to a 2k8s-edge node, or back. See README.md.
#
#   convert.sh convert|revert     in the pod of the Job that 2k8s-hub makes
#   convert.sh switch|settle ...  on the host, in a unit of its own that outlives the pod
#   convert.sh recover            on the host, at the first start after a reboot half way
#
# The file "converted" says which of the two the host runs. It changes in one step, at the end:
# before it, everything that ends the switch, a reboot too, leaves the host with what it had.
set -eu
set +x
umask 022

ROOT=${CONVERT_TEST_ROOT:-}
dir=/var/lib/2k8s-edge-convert # on the host
host=$ROOT/host                # the same directory in the pod
inputs=$ROOT/inputs
run=/run/2k8s-edge-convert     # empty after a reboot
unit=2k8s-edge-convert.service
new_units='kubelet.service 2k8s-kube-api.service'
units_dir=$ROOT/etc/systemd/system
kubelet_dir=$ROOT/var/lib/kubelet
guard=90-2k8s-edge-convert.conf
files=$ROOT$dir/files
saved=$ROOT$dir/saved
converted=$ROOT$dir/converted
cni=$ROOT/etc/cni/net.d/10-2k8s-edge.conflist
own=$ROOT$dir/own
unsettled=$ROOT$dir/unsettled # guards are there, and settle has not ended
ctr=$ROOT$dir/containerd      # with "path" if containerd's config is another for each side
settle_time=300
prepared=

log() { echo "convert: $*" >&2; }
die() { # on the host
    log "$*"
    printf '%s\n' "$*" >"$ROOT$dir/reason"
    exit 1
}

# --- in the pod ---

fail() {
    log "$*"
    [ -z "$prepared" ] || rm -rf "${host:?}/files" # the token is there
    printf 'failed: %s\n' "$*" | head -c 4000 >"$ROOT/dev/termination-log"
    exit 1
}

on_host() { nsenter -t 1 -m -- "$@"; }

# input copies an input to the host if the cluster has it.
input() {
    [ -s "$inputs/$1" ] || return 0
    (umask 077 && cat "$inputs/$1" >"$host/files/$1")
}

# has_time sets left to the seconds that the switch may take, and reports whether they will do.
has_time() {
    left=$((DEADLINE - $(date +%s) - settle_time))
    [ "$left" -ge 120 ]
}
time_left() { has_time || fail "too little time is left for the switch: raise nodeTimeout"; }

prepare_convert() {
    for f in token hub-ca.crt cluster-ca.crt client-ca.crt kubelet-config.yaml; do
        input "$f"
    done
    [ -s "$host/files/hub-ca.crt" ] || fail "the ConfigMap 2k8s-hub-ca has no certificate"
    [ -s "$host/files/cluster-ca.crt" ] || fail "the ConfigMap kube-root-ca.crt has no certificate"
    input sums
    [ -s "$host/files/sums" ] || fail "the ConfigMap edge-artifacts does not have the build"
    # Not downloaded if it is the build's.
    mkdir "$host/files/bin"
    cp "$host/files/2k8s-kube-api" "$host/files/bin/2k8s-kube-api-$KUBE_API_VERSION"
    # On the host: a mirror's certificate is one that the host trusts.
    on_host "$files/2k8s-kube-api" fetch --sums="$files/sums" --kubelet="$KUBELET_VERSION" --kube-api="$KUBE_API_VERSION" \
        --dir="$files" --timeout="${left}s" ${RELEASES_URL:+"--releases-url=$RELEASES_URL"} 2>"$host/files/err" ||
        fail "download: $(tail -n 1 "$host/files/err")"
    {
        for key in NODE_NAME HUB_URL NODE_LABELS NODE_TAINTS RESOLV_CONF POD_SIGNER RELEASES_URL HTTPS_PROXY NO_PROXY; do
            eval "printf '%s=%s\n' $key \"\${$key:-}\""
        done
        echo "HUB_CA=$ROOT$dir/files/hub-ca.crt"
        echo "CLUSTER_CA=$ROOT$dir/files/cluster-ca.crt"
        [ ! -e "$host/files/client-ca.crt" ] || echo "CLIENT_CA=$ROOT$dir/files/client-ca.crt"
        echo "TOKEN_FILE=$ROOT$dir/files/token"
        echo "KUBELET=$ROOT$dir/files/bin/kubelet-$KUBELET_VERSION"
        echo "KUBE_API=$ROOT$dir/files/bin/2k8s-kube-api-$KUBE_API_VERSION"
        echo "KUBELET_CONFIG=$ROOT$dir/files/kubelet-config.yaml"
    } >"$host/files/values"
}

# ended reports whether no switch is at work. Not with is-active: that says so while one settles.
ended() {
    case $(on_host systemctl show -p ActiveState "$unit") in
    ActiveState=inactive | ActiveState=failed) return 0 ;;
    esac
    return 1
}

# owner prints the Job of the last switch since the host started, which its unit names.
owner() { on_host sed -n 's/^Description=.* of the Job //p' "$ROOT/run/systemd/system/$unit" 2>/dev/null || :; }

# wait_for_other waits for the switch of another Job: it may end after its node is Ready.
wait_for_other() {
    ended || log "waits for the switch of the Job $(owner), which is still at work on this host"
    until ended; do
        has_time || fail "the switch of the Job $(owner) is still at work on this host"
        sleep 2
    done
}

# report waits until this Job's switch has ended, and says how.
report() {
    until ended; do sleep 2; done
    [ -e "$host/log" ] || {
        prepared=yes
        fail "the switch did not start: $err"
    }
    cat "$host/log" >&2
    result=$(cat "$host/result" 2>/dev/null) || {
        log "no result: the switch may still be at work" # so not with fail
        exit 1
    }
    [ "$result" = ok ] || fail "$result"
    log "done"
}

pod() {
    mode=$1 err=
    for v in "${KUBELET_VERSION:-}" "${KUBE_API_VERSION:-}"; do
        case $v in *[!A-Za-z0-9.+_-]*) fail "not a version: $v" ;; esac
    done
    on_host systemctl --version >/dev/null || fail "the host has no systemd"
    # A kubelet that does not know of this pod's container, such as an edgecore that has just started,
    # makes it again: the switch has begun then, or is over.
    if [ -n "${SWITCH:-}" ] && [ "$(owner)" = "$SWITCH" ] && { ! ended || [ -e "$host/result" ]; }; then
        log "this pod was started again; its switch has begun already"
        report
        return
    fi
    wait_for_other
    time_left

    chmod 700 "$host"
    rm -rf "$host/files" "$host/result" "$host/log"
    mkdir "$host/files"
    prepared=yes
    cp "$src"/* "$host/files/"
    if [ "$mode" = convert ]; then
        prepare_convert
        time_left
    fi
    # Not with systemd-run: an older one does not know ExecStopPost.
    on_host sh -c "mkdir -p $ROOT/run/systemd/system && cat >$ROOT/run/systemd/system/$unit" <<END
[Unit]
Description=Switch between KubeEdge and 2k8s-edge of the Job ${SWITCH:-}

[Service]
ExecStart=/bin/sh $ROOT$dir/files/convert.sh switch $mode $((DEADLINE - settle_time)) ${KUBELET_VERSION:-}
ExecStopPost=/bin/sh $ROOT$dir/files/convert.sh settle
RuntimeMaxSec=$left
TimeoutStopSec=$settle_time
END
    on_host systemctl daemon-reload
    prepared= # the unit's from here
    log "switching; this pod may be killed meanwhile, which changes nothing"
    # Not with --wait: that needs a D-Bus daemon, which a host may not have.
    err=$(on_host systemctl start "$unit" 2>&1) || :
    report
}

# --- on the host ---

# put_guards lets only one side start: the one that "converted" names, or during a switch the
# one in $run. Of the conditions with a "|", one is enough. The first start after a reboot
# half way does what settle could not.
put_guards() {
    : >"$unsettled"
    put_guard edgecore.service to-2k8s-edge "!$dir/converted" to-kubeedge
    for u in $new_units; do
        put_guard "$u" to-kubeedge "$dir/converted" to-2k8s-edge
    done
    sync
    systemctl daemon-reload
}

put_guard() { # <unit> <not while> <if> <or while>
    mkdir -p "$units_dir/$1.d"
    cat >"$units_dir/$1.d/$guard" <<END
[Unit]
ConditionPathExists=!$run/$2
ConditionPathExists=|$3
ConditionPathExists=|$run/$4

[Service]
ExecStartPre=-/bin/sh -c '[ -e $ROOT$run ] || [ ! -e $unsettled ] || sh $files/convert.sh recover'
END
}

recover() {
    if [ -e "$converted" ]; then (use_containerd new) || :; else old_containerd; fi
    forget
    rm -f "$files/token" "$ROOT/etc/2k8s-kube-api/bootstrap-token" "$unsettled"
}

drop_guards() {
    rm -f "$unsettled"
    for u in "$@"; do
        rm -f "${units_dir:?}/${u:?}.d/${guard:?}"
        rmdir "${units_dir:?}/${u:?}.d" 2>/dev/null || :
    done
    systemctl daemon-reload
}

is_active() { systemctl is-active --quiet "$1"; }

stop_edgecore() { systemctl stop edgecore.service 2>/dev/null || ! is_active edgecore.service || die "cannot stop edgecore"; }

stop_new() { sh "$files/join.sh" stop || die "cannot stop the kubelet and 2k8s-kube-api"; }

# start_steady starts units and looks again after a while.
start_steady() {
    systemctl reset-failed "$@" 2>/dev/null || :
    systemctl start "$@" || return 1
    sleep "${CONVERT_TEST_STEADY:-10}"
    for u in "$@"; do
        is_active "$u" || return 1
    done
}

# forget drops what one kubelet keeps of its config, and another may refuse to start with.
forget() { rm -f "${kubelet_dir:?}/cpu_manager_state" "${kubelet_dir:?}/memory_manager_state"; }

clean_new() { sh "$files/join.sh" reset --keep-pods; }

show() { systemctl show -p "$1" "${2:-edgecore.service}" | sed "s/^$1=//"; }

binary_of() { show ExecStart "$1" | sed -n 's/^{ path=\([^ ;]*\) .*/\1/p'; }
config_of() { show ExecStart "$1" | sed -n 's/.* -\{1,2\}c\(onfig\)\{0,1\}[= ]\([^ ;]*\).*/\2/p'; }
why() { [ ! -s "$files/err" ] || printf ': %s' "$(tail -n 1 "$files/err")"; }

# --- containerd's cgroup driver, which must be that of the kubelet ---

# drivers prints "<runtime> <driver>" for each runtime of a config that runs runc, by what
# containerd itself makes of the config, its defaults and its imports.
drivers() {
    "$containerd" --config "$1" config dump 2>"$files/err" | awk '
        /^[ \t]*\[/ {
            gsub(/["\047 \t]/, ""); name = ""
            if (sub(/^.*\.containerd\.runtimes\./, "") && sub(/\].*$/, "")) name = $0
            options = sub(/\.options$/, "", name)
            next
        }
        name == "" { next }
        !options && $1 == "runtime_type" && $3 ~ /io\.containerd\.runc\.v[12]/ { runc[name] = 1 }
        options && $1 == "SystemdCgroup" && $3 == "true" { systemd[name] = 1 }
        END { for (n in runc) print n, (n in systemd ? "systemd" : "cgroupfs") }'
}

# with_driver prints a config with another driver for its runtimes; drivers says whether it took.
with_driver() { # <config> <driver> <runtimes>
    version=$(sed -n 's/^version *= *\([0-9]*\).*/\1/p' "$1")
    awk -v names="$3" -v on="$([ "$2" = systemd ] && echo true || echo false)" -v version="$version" '
        function set(header) { print header; print "  SystemdCgroup = " on }
        BEGIN {
            split(names, list); for (i in list) wanted[list[i]] = 1
            q = "\""; plugin = version == 3 ? "io.containerd.cri.v1.runtime" : "io.containerd.grpc.v1.cri"
        }
        /^[ \t]*\[/ {
            tables = 1; options = 0; header = $0; sub(/[ \t]*#.*$/, "", header)
            name = header; gsub(/["\047 \t]/, "", name)
            if (sub(/^.*\.containerd\.runtimes\./, "", name) && sub(/\]$/, "", name)) {
                if (sub(/\.options$/, "", name)) {
                    if (name in wanted) { options = 1; done[name] = 1; set($0); next }
                } else if (name in wanted) table[name] = header
            }
        }
        options && /^[ \t]*SystemdCgroup[ \t]*=/ { next }
        { print }
        END {
            if (version == "" && !tables) print "version = 2" # else it is 1, and drivers will tell
            for (n in wanted) if (!(n in done)) {
                if (!(n in table)) {
                    table[n] = "[plugins." q plugin q ".containerd.runtimes." q n q "]"
                    print table[n]; print "  runtime_type = " q "io.containerd.runc.v2" q
                }
                sub(/\]$/, ".options]", table[n]); set(table[n])
            }
        }' "$1"
}

# containerd_unit finds containerd and its config.
containerd_unit() {
    containerd=$ROOT$(binary_of containerd.service)
    [ -n "${containerd#"$ROOT"}" ] || die "cannot tell the cgroup driver of containerd: the host has no containerd.service"
    config=$(config_of containerd.service)
    config=$ROOT${config:-/etc/containerd/config.toml}
    [ ! -L "$config" ] || config=$(readlink -f "$config")
}

# other_driver makes $ctr/<to> of $ctr/<from>, for another driver. Next to the config, as this may
# import files by names that start there.
other_driver() { # <from> <to> <driver> <drivers of from>
    mkdir -p "$(dirname "$config")"
    trial=$config.2k8s-edge
    if [ -e "$ctr/$1" ]; then cp -p "$ctr/$1" "$trial"; else : >"$trial"; fi
    names=$(echo "$4" | awk -v d="$3" 'NF && $2 != d { printf "%s ", $1 }')
    cp -p "$trial" "$ctr/$2.new"
    with_driver "$trial" "$3" "$names" >"$ctr/$2.new"
    cat "$ctr/$2.new" >"$trial"
    got=$(drivers "$trial")
    rm -f "$trial"
    if [ -z "$got" ] || echo "$got" | grep -qv " $3\$"; then
        rm -f "$ctr/$2.new"
        die "cannot give containerd the cgroup driver $3 in ${config#"$ROOT"}: set SystemdCgroup for all runtimes there, or in what it imports$(why)"
    fi
    mv -f "$ctr/$2.new" "$ctr/$2"
}

ask_ctr() { ctr "$@" || die "cannot tell what uses containerd: ctr fails"; }

# plan_containerd prepares the config for the kubelet, if edgecore's has another driver. It
# changes nothing, and refuses when containerd is not this node's alone: it must be restarted.
plan_containerd() {
    driver=$(sed -n 's/^cgroupDriver: *"\{0,1\}\([a-z]*\).*/\1/p' "$files/kubelet-config.yaml")
    old_containerd # what a failure has left
    [ ! -e "$ctr" ] || die "containerd still has the config of another try"
    [ -n "$driver" ] || return 0 # the kubelet's own choice
    containerd_unit
    trial=$config
    [ -e "$config" ] || { trial=$files/none.toml && : >"$trial"; }
    now=$(drivers "$trial")
    [ -n "$now" ] || die "cannot tell the cgroup driver of containerd$(why)"
    echo "$now" | grep -qv " $driver\$" || return 0
    log "containerd's cgroup driver is not $driver"
    PATH=$PATH:$(dirname "$containerd")
    namespaces=$(ask_ctr namespaces list -q)
    for ns in $namespaces; do
        [ "$ns" != k8s.io ] || continue
        others=$(ask_ctr -n "$ns" containers list -q)
        [ -z "$others" ] || die "containerd needs a restart for the cgroup driver $driver, but has containers of others, in the namespace $ns"
    done
    mkdir "$ctr"
    [ ! -e "$config" ] || cp -p "$config" "$ctr/old"
    echo "$config" >"$ctr/path" # after "old": without that, there was no config
    other_driver old new "$driver" "$now"
}

# plan_containerd_back keeps what was changed in the config since the conversion.
plan_containerd_back() {
    [ -e "$ctr/path" ] || return 0
    containerd_unit
    [ "$config" = "$(cat "$ctr/path")" ] || die "containerd has another config now: ${config#"$ROOT"}"
    ! cmp -s "$config" "$ctr/new" || return 0
    [ -e "$config" ] || die "containerd's config ${config#"$ROOT"} is gone"
    now=$(drivers "$config")
    driver=cgroupfs
    ! echo "$now" | grep -q ' cgroupfs$' || driver=systemd
    cp -p "$config" "$ctr/now"
    other_driver now old "$driver" "$now"
    mv -f "$ctr/now" "$ctr/new"
}

# use_containerd gives containerd the config of a side; its containers run on.
use_containerd() { # old|new
    [ -e "$ctr/path" ] || return 0
    config=$(cat "$ctr/path")
    rm -f "${config:?}.2k8s-edge"
    if [ -e "$ctr/$1" ]; then
        ! cmp -s "$ctr/$1" "$config" || return 0
        { cp -p "$ctr/$1" "$config.2k8s-edge" && sync && mv -f "$config.2k8s-edge" "$config"; } || die "cannot write ${config#"$ROOT"}"
    else
        [ -e "$config" ] || return 0
        rm -f "${config:?}"
    fi
    sync
    systemctl restart containerd.service || die "containerd does not start with the cgroup driver of the $1 kubelet"
}

# ---

# save copies what edgecore needs to start: KubeEdge's files may be cleaned up later.
save() {
    fragment=$(show FragmentPath)
    [ -n "$fragment" ] || die "edgecore.service has no unit file"
    binary=$(binary_of edgecore.service)
    [ -n "$binary" ] || die "edgecore.service does not tell its binary"
    config=$(config_of edgecore.service)
    config=${config:-/etc/kubeedge/config/edgecore.yaml}
    [ -r "$ROOT$config" ] || die "edgecore has no config $config"
    db=$(sed -n 's/^ *dataSource: *"\{0,1\}\([^" ]*\).*/\1/p' "$ROOT$config" | head -n 1)
    db=${db:-/var/lib/kubeedge/edgecore.db}
    [ -f "$ROOT$db" ] || die "edgecore has no database $db"
    new=$ROOT$dir/saved.new
    rm -rf "${new:?}"
    mkdir "$new"
    for f in "$fragment" "$binary" "$config" /etc/kubeedge/ca /etc/kubeedge/certs; do
        [ -e "$ROOT$f" ] || continue
        mkdir -p "$new/files$(dirname "$f")"
        cp -RpL "$ROOT$f" "$new/files$f"
        echo "$f" >>"$new/paths"
    done
    echo "$fragment" >"$new/unit"
    echo "$db" >"$new/db"
    rm -rf "${saved:?}"
    mv "$new" "$saved"
}

restore() {
    while IFS= read -r f; do
        [ -e "$ROOT$f" ] || {
            mkdir -p "$ROOT$(dirname "$f")"
            cp -Rp "$saved/files$f" "$ROOT$f"
        }
    done <"$saved/paths"
    # Disabling a unit whose file is elsewhere has removed the link to it.
    systemctl daemon-reload
    [ -n "$(show FragmentPath)" ] || cp "$saved/files$(cat "$saved/unit")" "$units_dir/edgecore.service"
    # Its copy of the cluster is as old as the conversion: it would start the pods of then.
    db=$ROOT$(cat "$saved/db")
    rm -f "${db:?}" "${db:?}-journal" "${db:?}-wal" "${db:?}-shm"
}

value() { sed -n "s/^$1=//p" "$2"; }

seconds_left() {
    s=$(($1 - $(date +%s)))
    [ "$s" -gt 0 ] || die "no time is left"
    echo "$s"
}

# try runs a command with the proxy of a file with values, and dies with its last line.
try() { # <what fails> <file> <command> ...
    what=$1 values=$2
    shift 2
    HTTPS_PROXY=$(value HTTPS_PROXY "$values") NO_PROXY=$(value NO_PROXY "$values") "$@" 2>"$files/err" || {
        cat "$files/err" >&2
        die "$what$(why)"
    }
    cat "$files/err" >&2
}

convert() { # <until> <kubelet version>
    is_active edgecore.service || die "edgecore does not run on this host"
    kube_api=$(value KUBE_API "$files/values")
    hub_url=$(value HUB_URL "$files/values")
    # With edgecore still at work.
    try "this host cannot join" "$files/values" "$kube_api" check --hub-url="$hub_url" --hub-ca="$files/hub-ca.crt" \
        --cert=/nonexistent --key=/nonexistent --bootstrap-token-file="$files/token"
    plan_containerd
    save
    clean_new # what a switch that a reboot ended has left
    rm -f "$converted"
    # What was not there before the first try is taken away if edgecore comes back.
    [ -e "$cni" ] || : >"$own-cni"
    ip link show dummy-edge-dns >/dev/null 2>&1 || : >"$own-dns"
    : >"$ROOT$run/to-2k8s-edge"
    put_guards
    stop_edgecore
    forget
    use_containerd new
    JOIN_TIMEOUT=$(seconds_left "$1")
    export JOIN_TIMEOUT
    try "join" "$files/values" sh "$files/join.sh" -f "$files/values"
    left=$(seconds_left "$1")
    try "the node does not become Ready" "$files/values" "$kube_api" check --wait-for-node --ready-as="$2" --hub-url="$hub_url" --timeout="${left}s"
    : >"$converted.new"
    sync
    mv -f "$converted.new" "$converted"
    sync
}

revert() { # <until>
    if ! [ -e "$converted" ] || ! [ -s "$saved/paths" ]; then
        die "this host was not converted from KubeEdge"
    fi
    plan_containerd_back
    env=$ROOT/opt/2k8s-edge/etc/node.env
    : >"$ROOT$run/to-kubeedge"
    restore
    put_guards
    systemctl enable --quiet edgecore.service || die "cannot enable edgecore"
    stop_new
    forget
    use_containerd old
    systemctl start edgecore.service || die "edgecore does not start"
    left=$(seconds_left "$1")
    # Not through edgecore's own API: that needs a token.
    try "the node does not become Ready" "$env" "$files/2k8s-kube-api" check --wait-for-node --direct --ready-as='*-kubeedge-*' \
        --hub-url="$(value HUB_URL "$env")" --timeout="${left}s"
    rm -f "$converted"
    sync
}

switch() { # convert|revert <until> [<kubelet version>]
    rm -rf "${ROOT}${run:?}"
    rm -f "$ROOT$dir/reason"
    mkdir -p "$ROOT$run"
    "$@"
}

# settle runs after switch, however that ended, and sees to the side that "converted" names.
settle() {
    asked=to-kubeedge
    [ ! -e "$converted" ] || asked=to-2k8s-edge
    result=ok
    [ -e "$ROOT$run/$asked" ] || result=$(cat "$ROOT$dir/reason" 2>/dev/null) || result="the switch was ended: ${SERVICE_RESULT:-unknown}"
    if [ -e "$ROOT$run/to-2k8s-edge" ] || [ -e "$ROOT$run/to-kubeedge" ]; then
        if [ -e "$converted" ]; then
            settle_new
        else
            settle_edgecore
        fi
    elif [ ! -e "$converted" ]; then
        old_containerd # nothing was changed but the plan for it
    fi
    printf '%s\n' "$result" >"$ROOT$dir/result"
    rm -rf "${ROOT}${run:?}" "${files:?}"
    rm -f "$ROOT$dir/reason"
    sync
}

# unsteady adds to the result that a unit does not run on.
unsteady() {
    [ "$result" != ok ] || result="the host was switched"
    result="$result; $* does not keep running"
}

settle_new() {
    if [ -e "$ROOT$run/to-kubeedge" ]; then
        log "going back to 2k8s-edge"
        (stop_edgecore) || :
        rm -f "$ROOT$run/to-kubeedge"
        forget
        (use_containerd new) || :
    fi
    # shellcheck disable=SC2086
    start_steady $new_units || unsteady "kubelet or 2k8s-kube-api"
    systemctl disable --quiet edgecore.service || :
    # The node is like any other now; only edgecore keeps its guard.
    # shellcheck disable=SC2086
    drop_guards $new_units
}

old_containerd() {
    if (use_containerd old); then rm -rf "${ctr:?}"; fi
}

settle_edgecore() {
    if [ -e "$ROOT$run/to-2k8s-edge" ]; then
        log "going back to edgecore"
        (stop_new) || :
        rm -f "$ROOT$run/to-2k8s-edge"
        forget
    fi
    old_containerd
    # Of the DaemonSets that had started; containerd would go on with this network.
    [ ! -e "$own-cni" ] || rm -f "$cni" "$own-cni"
    [ ! -e "$own-dns" ] || {
        ip link delete dummy-edge-dns 2>/dev/null || :
        rm -f "$own-dns"
    }
    start_steady edgecore.service || unsteady edgecore
    (clean_new) || :
    # shellcheck disable=SC2086
    drop_guards edgecore.service $new_units
}

src=$(cd -- "$(dirname -- "$0")" && pwd)
case ${1:-} in
convert | revert) pod "$1" ;;
switch | settle | recover)
    exec 2>>"$ROOT$dir/log" >&2
    "$@"
    ;;
*)
    log "usage: convert.sh convert|revert"
    exit 2
    ;;
esac
