#!/bin/sh
# Switches this host from KubeEdge's edgecore to a 2k8s-edge node, or back. See README.md.
#
#   convert.sh check  2k8s-edge|kubeedge [-f <values>]                             changes nothing that runs
#   convert.sh start  2k8s-edge|kubeedge [-f <values>] --id <id> --until <epoch>   returns once the switch runs
#   convert.sh status [--wait <seconds>]
#
# Exit codes: 0 done, 1 unknown, 2 refused and nothing changed, 3 failed and back on the side of before,
# 4 still at work. The switch itself, "switch" and "settle", is a unit that outlives its caller, and
# "recover" runs at the first start after a reboot half way.
#
# The file "converted" says which of the two the host runs. It changes in one step, at the end:
# before it, everything that ends the switch, a reboot too, leaves the host with what it had.
# shellcheck disable=SC2329 # "switch", "settle" and "recover" call the functions below
set -eu
set +x # the token must not get into a trace
umask 022

ROOT=${CONVERT_TEST_ROOT:-}
dir=/var/lib/2k8s-edge-convert
token_file=$ROOT/run/2k8s-edge-convert.token # not on disk: no end can be sure to delete it there
run=/run/2k8s-edge-convert                   # empty after a reboot; the node agent changes nothing while it is there
unit=2k8s-edge-convert.service
new_units='kubelet.service 2k8s-kube-api.service'
units_dir=$ROOT/etc/systemd/system
kubelet_dir=$ROOT/var/lib/kubelet
guard=90-2k8s-edge-convert.conf
files=$ROOT$dir/files
stage=$ROOT$dir/check # what files is to a check
cached=$ROOT$dir/bin  # the kubelet that a check has downloaded
saved=$ROOT$dir/saved
converted=$ROOT$dir/converted
cni=$ROOT/etc/cni/net.d/10-2k8s-edge.conflist
own=$ROOT$dir/own
unsettled=$ROOT$dir/unsettled # guards are there, and settle has not ended
ctr=$ROOT$dir/containerd      # with "path" if containerd's config is another for each side
dropin=$units_dir/containerd.service.d/50-2k8s-edge.conf # the node agent's, for another containerd
last=$ROOT$dir/last           # id= and to= of the last switch
begun=$ROOT$dir/begun         # that switch has run
result=$ROOT$dir/result       # how it ended: ok, or why not
reason=$ROOT$dir/reason
settle_time=300 # of --until, kept for the way back
room=600        # MiB: the binaries, twice

log() { echo "convert: $*" >&2; }
die() { # in the switch, or in what a check shares with it
    log "$*"
    printf '%s\n' "$*" >"$reason"
    exit 1
}

# --- for the caller ---

value() { sed -n "s/^$1=//p" "$2" 2>/dev/null | tail -n 1; }
show() { systemctl show -p "$1" "${2:-edgecore.service}" | sed "s/^$1=//"; }
one_line() { tr -s '[:space:][:cntrl:]' ' ' | cut -c 1-1000; }

side() {
    if [ -e "$converted" ]; then
        echo 2k8s-edge
    elif [ -n "$(show FragmentPath)" ]; then
        echo kubeedge
    elif [ -e "$ROOT/opt/2k8s-edge/etc/node.env" ]; then
        echo 2k8s-edge
    else
        echo none
    fi
}

said=
# say prints the result and ends the script.
say() { # <exit code> <state> <phase> <to> <id> <reason>
    said=$1
    now_side=$(side)
    printf 'side=%s\nstate=%s\nphase=%s\nto=%s\nid=%s\nreason=%s\n' "$now_side" "$2" "$3" "$4" "$5" "$(printf %s "$6" | one_line)" >&3
    exit "$1"
}
refuse() {
    log "$*"
    say 2 refused "" "${to:-}" "${id:-}" "$*"
}

staged= # what is to be deleted, with the token, if this process ends
at_exit() {
    code=$?
    [ -z "$staged" ] || rm -rf "${staged:?}" "${token_file:?}"
    [ -z "$said" ] || exit "$said"
    [ "$code" != 0 ] || code=1 # it has said nothing
    printf 'state=unknown\nreason=convert.sh ended unexpectedly, see its log on stderr\n' >&3
    exit 1
}

usage() {
    sed -n '4,6s/^# *//p' "$0" >&2
    refuse "wrong options"
}

# ended reports whether no switch is at work. Not with is-active: that says so while one settles.
ended() {
    case $(show ActiveState "$unit") in inactive | failed) return 0 ;; esac
    return 1
}

# status says how far the last switch is.
status() {
    id=$(value id "$last") to=$(value to "$last")
    if [ -z "$id" ]; then # and systemd may not even run here
        say 2 none "" "" "" "no switch was ever started on this host"
    elif ! ended; then
        say 4 running "$(cat "$ROOT$run/phase" 2>/dev/null || echo prepare)" "$to" "$id" ""
    elif [ ! -e "$begun" ]; then
        say 3 failed "" "$to" "$id" "the switch did not start"
    fi
    why=$(cat "$result" 2>/dev/null) || why="the host was started again during the switch"
    if [ "$why" = ok ]; then
        say 0 "done" "" "$to" "$id" ""
    elif [ "$(side)" != "$to" ]; then
        say 3 failed "" "$to" "$id" "$why"
    elif [ ! -e "$result" ]; then # it was ready before that start
        say 0 "done" "" "$to" "$id" ""
    fi
    say 1 failed "" "$to" "$id" "$why"
}

# read_values reads KEY=value lines: those of join.sh, SUMS and KUBELET_VERSION. A relative path is one beside them.
read_values() {
    [ -r "$1" ] || refuse "cannot read $1"
    beside=$(cd -- "$(dirname -- "$1")" && pwd)
    while IFS= read -r line || [ -n "$line" ]; do
        case $line in '' | '#'*) continue ;; *=*) ;; *) refuse "a line of $1 is not KEY=value" ;; esac
        key=${line%%=*} val=${line#*=}
        case $key in
        HUB_CA | CLUSTER_CA | CLIENT_CA | KUBELET | KUBE_API | KUBELET_CONFIG | OFFLINE_WRITES | SUMS)
            case $val in '' | /*) ;; *) val=$beside/$val ;; esac
            ;;
        NODE_NAME | HUB_URL | NODE_LABELS | NODE_TAINTS | RESOLV_CONF | POD_SIGNER | RELEASES_URL | HTTPS_PROXY | NO_PROXY) ;;
        KUBELET_VERSION) case $val in *[!A-Za-z0-9.+_-]*) refuse "KUBELET_VERSION is not a version" ;; esac ;;
        TOKEN_FILE) refuse "the bootstrap token is read from stdin, not from TOKEN_FILE" ;;
        *) refuse "unknown key '$key'" ;;
        esac
        case $val in *[!][A-Za-z0-9._:/,=@%+~-]*) refuse "$key has a character that is not allowed" ;; esac
        eval "$key=\$val"
    done <"$1"
}

# version_of prints the version by which the build's sums know a binary.
version_of() { # <file> <component>
    sum=$(sha256sum <"$1") || return 1
    sed -n "s/^${sum%% *}  $2-\(.*\)-linux-[a-z0-9]*\$/\1/p" "$SUMS" | head -n 1
}

# gather puts all that a switch needs into $files, and checks it.
gather() {
    mkdir -p "$ROOT$dir"
    chmod 700 "$ROOT$dir"
    free=$(df -Pk "$ROOT$dir" | awk 'NR == 2 { print int($4 / 1024) }')
    [ "$free" -ge "$room" ] || refuse "$dir has $free MiB free, and a switch needs $room"
    rm -rf "${files:?}"
    staged=$files
    mkdir -p "$files/bin"
    node=$src
    [ -e "$node/join.sh" ] || node=$src/../node
    for f in join.sh kubelet-config.yaml kubelet.service 2k8s-kube-api.service 2k8s-kube-api-failed.service; do
        [ -s "$node/$f" ] || refuse "there is no $f in $src, nor in ../node"
    done
    cp "$src/convert.sh" "$node/join.sh" "$node/kubelet-config.yaml" "$node"/*.service "$files/" || refuse "cannot copy the files of $node"
    if [ "$to" = kubeedge ]; then gather_back; else gather_new; fi
}

gather_back() {
    if ! [ -e "$converted" ] || ! [ -s "$saved/paths" ]; then
        refuse "this host was not converted from KubeEdge"
    fi
    KUBE_API=${KUBE_API:-$ROOT/opt/2k8s-edge/bin/2k8s-kube-api} # a copy: the switch deletes it
    cp "$KUBE_API" "$files/2k8s-kube-api" || refuse "cannot read $KUBE_API"
    chmod 755 "$files/2k8s-kube-api"
    if ! command -v openssl >/dev/null; then
        log "no openssl: whether edgecore's certificate is still valid is not checked"
        return
    fi
    cert=$saved/files/etc/kubeedge/certs/server.crt
    [ ! -e "$cert" ] || openssl x509 -noout -checkend 86400 -in "$cert" >/dev/null 2>&1 ||
        refuse "edgecore's certificate has ended, or does so within a day: nothing renews it"
}

gather_new() {
    [ -n "$KUBE_API" ] || [ ! -e "$src/2k8s-kube-api" ] || KUBE_API=$src/2k8s-kube-api # that of the package
    for key in HUB_CA CLUSTER_CA KUBE_API SUMS; do # join.sh looks at the rest
        eval "[ -n \"\$$key\" ]" || refuse "$key is required"
    done
    for key in HUB_CA CLUSTER_CA CLIENT_CA KUBE_API KUBELET KUBELET_CONFIG OFFLINE_WRITES SUMS; do
        eval "f=\$$key"
        [ -z "$f" ] || [ -s "$f" ] || refuse "$key: cannot read $f"
    done
    [ -n "$KUBELET$KUBELET_VERSION" ] || refuse "KUBELET or KUBELET_VERSION is required"
    is_active edgecore.service || refuse "edgecore does not run on this host"
    config=$(edgecore_config)
    [ -r "$ROOT$config" ] || refuse "edgecore has no config $config"
    is=$(sed -n 's/^ *hostnameOverride: *["'"'"']\{0,1\}\([^"'"'"' ]*\).*/\1/p' "$ROOT$config" | head -n 1)
    is=${is:-$(uname -n | tr '[:upper:]' '[:lower:]')}
    [ "${NODE_NAME:-$is}" = "$is" ] || refuse "NODE_NAME is '$NODE_NAME', but this host is the node $is"
    token=
    read -r token || : # there may be no newline
    printf '%s\n' "$token" | grep -Eqx '[a-z0-9]{6}\.[a-z0-9]{16}' || refuse "there is no bootstrap token on stdin"

    (umask 077 && printf '%s\n' "$token" >"$token_file")

    kube_api_version=$(version_of "$KUBE_API" 2k8s-kube-api)
    [ -n "$kube_api_version" ] || refuse "KUBE_API: $KUBE_API is no 2k8s-kube-api of SUMS"
    kube_api=$files/bin/2k8s-kube-api-$kube_api_version
    cp "$KUBE_API" "$kube_api"
    chmod 755 "$kube_api"
    if [ -n "$KUBELET" ]; then
        version=$(version_of "$KUBELET" kubelet)
        [ -n "$version" ] || refuse "KUBELET: $KUBELET is no kubelet of SUMS"
        [ "${KUBELET_VERSION:-$version}" = "$version" ] || refuse "KUBELET is of version $version, not $KUBELET_VERSION"
        KUBELET_VERSION=$version
        cp "$KUBELET" "$files/bin/kubelet-$version"
    else
        [ ! -e "$cached/kubelet-$KUBELET_VERSION" ] || cp "$cached/kubelet-$KUBELET_VERSION" "$files/bin/"
        # What is there already with the right sum is not downloaded.
        HTTPS_PROXY=$HTTPS_PROXY NO_PROXY=$NO_PROXY "$kube_api" fetch --sums="$SUMS" --kubelet="$KUBELET_VERSION" --kube-api="$kube_api_version" \
            --dir="$files" --timeout=30m ${RELEASES_URL:+"--releases-url=$RELEASES_URL"} 2>"$files/err" ||
            refuse "download$(why)"
        rm -rf "${cached:?}"
        mkdir "$cached"
        cp "$files/bin/kubelet-$KUBELET_VERSION" "$cached/"
    fi
    chmod 755 "$files/bin/kubelet-$KUBELET_VERSION"

    cp "$HUB_CA" "$files/hub-ca.crt"
    cp "$CLUSTER_CA" "$files/cluster-ca.crt"
    [ -z "$CLIENT_CA" ] || cp "$CLIENT_CA" "$files/client-ca.crt"
    [ -z "$KUBELET_CONFIG" ] || cp "$KUBELET_CONFIG" "$files/kubelet-config.yaml"
    [ -z "$OFFLINE_WRITES" ] || cp "$OFFLINE_WRITES" "$files/offline-writes.yaml"
    {
        for key in NODE_NAME HUB_URL NODE_LABELS RESOLV_CONF POD_SIGNER RELEASES_URL HTTPS_PROXY NO_PROXY; do
            eval "printf '%s=%s\n' $key \"\$$key\""
        done
        [ "$NODE_TAINTS" = unset ] || echo "NODE_TAINTS=$NODE_TAINTS"
        echo "HUB_CA=$files/hub-ca.crt"
        echo "CLUSTER_CA=$files/cluster-ca.crt"
        [ -z "$CLIENT_CA" ] || echo "CLIENT_CA=$files/client-ca.crt"
        [ -z "$OFFLINE_WRITES" ] || echo "OFFLINE_WRITES=$files/offline-writes.yaml"
        echo "TOKEN_FILE=$token_file"
        echo "KUBELET=$files/bin/kubelet-$KUBELET_VERSION"
        echo "KUBE_API=$files/bin/2k8s-kube-api-$kube_api_version"
        echo "KUBELET_CONFIG=$files/kubelet-config.yaml"
    } >"$files/values"
    rm -f "$reason"
    # With set -e, which "||" would end.
    set +e
    (
        set -e
        try "the values" "$files/values" sh "$files/join.sh" verify -f "$files/values"
        try_host "$KUBELET_VERSION"
        [ "$command" != check ] || plan_containerd # the switch makes its own
    )
    code=$?
    set -e
    why=$(cat "$reason" 2>/dev/null) || why="the checks ended unexpectedly"
    rm -f "$reason"
    [ "$code" = 0 ] || refuse "$why"
}

begin() { # check|start 2k8s-edge|kubeedge ...
    command=$1 to=${2:-}
    case $to in 2k8s-edge | kubeedge) ;; *) usage ;; esac
    shift 2
    id='' until='' values=''
    # shellcheck disable=SC2034 # read by eval
    NODE_NAME='' HUB_URL='' HUB_CA='' CLUSTER_CA='' CLIENT_CA='' KUBELET='' KUBELET_VERSION='' KUBE_API='' KUBELET_CONFIG='' OFFLINE_WRITES='' SUMS=''
    # shellcheck disable=SC2034
    NODE_LABELS='' NODE_TAINTS=unset RESOLV_CONF='' POD_SIGNER='' RELEASES_URL='' HTTPS_PROXY='' NO_PROXY=''
    unset https_proxy no_proxy
    while [ $# -gt 0 ]; do
        [ $# -ge 2 ] || usage
        case $command$1 in
        check-f | start-f) values=$2 ;;
        start--id) id=$2 ;;
        start--until) until=$2 ;;
        *) usage ;;
        esac
        shift 2
    done
    command -v systemctl >/dev/null || refuse "the host has no systemd"
    if [ "$command" = start ]; then
        case $id in '' | *[!A-Za-z0-9._:/-]*) refuse "--id must be 1 to 128 of A-Z a-z 0-9 . _ : / -" ;; esac
        [ "${#id}" -le 128 ] || refuse "--id must be 1 to 128 of A-Z a-z 0-9 . _ : / -"
        case $until in '' | *[!0-9]*) refuse "--until must be the time in seconds since 1970" ;; esac
    fi
    mkdir -p "$ROOT$dir" "$ROOT/run"
    exec 9>"$ROOT$dir/lock"
    flock -n 9 || refuse "another convert.sh is at work on this host"
    if [ "$command" = start ] && [ "$(value id "$last")" = "$id" ] && { ! ended || [ -e "$begun" ]; }; then
        status
    fi
    ended || refuse "the switch $(value id "$last") is at work on this host"
    now_side=$(side)
    [ "$now_side" != "$to" ] || say 0 "done" "" "$to" "$id" "the host runs $to already"
    [ "$now_side" != none ] || refuse "this host runs neither KubeEdge nor 2k8s-edge"
    if [ "$command" = check ]; then
        files=$stage
        ctr=$stage/containerd
    else
        [ $((until - $(date +%s))) -ge $((settle_time + 120)) ] || refuse "too little time is left until --until: 5 minutes are for the way back, and 2 are needed"
    fi
    [ -z "$values" ] || read_values "$values"
    gather
    if [ "$command" = check ]; then
        log "all is there for the switch to $to"
        say 0 checked "" "$to" "" ""
    fi

    left=$((until - $(date +%s) - settle_time))
    [ "$left" -ge 120 ] || refuse "too little time is left after the download: raise --until"
    rm -f "$begun" "$result" "$reason" "$ROOT$dir/log"
    printf 'id=%s\nto=%s\n' "$id" "$to" >"$last.new"
    mv -f "$last.new" "$last"
    # Not with systemd-run: an older one does not know ExecStopPost.
    mkdir -p "$ROOT/run/systemd/system"
    cat >"$ROOT/run/systemd/system/$unit" <<END
[Unit]
Description=Switch between KubeEdge and 2k8s-edge

[Service]
ExecStart=/bin/sh $files/convert.sh switch $to $((until - settle_time)) ${KUBELET_VERSION:-}
ExecStopPost=/bin/sh $files/convert.sh settle
RuntimeDirectory=${run#/run/}
RuntimeMaxSec=$left
TimeoutStopSec=$settle_time
END
    systemctl daemon-reload
    staged= # the unit's from here
    # Not with --wait: that needs a D-Bus daemon, which a host may not have.
    err=$(systemctl start "$unit" 2>&1 3>&- 9>&-) || {
        [ -e "$begun" ] || {
            staged=$files
            refuse "the switch did not start: $err"
        }
    }
    status
}

# --- the switch, in its unit ---

phase() { echo "$1" >"$ROOT$run/phase"; }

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
    if [ -e "$converted" ]; then
        (use_containerd new) || :
    else
        old_containerd
        drop_own
    fi
    forget
    rm -f "$ROOT/etc/2k8s-kube-api/bootstrap-token" "$unsettled"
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

binary_of() { show ExecStart "$1" | sed -n 's/^{ path=\([^ ;]*\) .*/\1/p'; }
config_of() { config_in "$(show ExecStart "$1")"; }
config_in() { printf '%s\n' "$1" | sed -n 's/.* -\{1,2\}c\(onfig\)\{0,1\}[= ]\([^ ;]*\).*/\2/p'; }
edgecore_config() {
    c=$(config_of edgecore.service)
    echo "${c:-/etc/kubeedge/config/edgecore.yaml}"
}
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
containerd_unit() { # the host's own, which edgecore gets
    if [ -e "$dropin" ]; then
        host_command=$(sed -n 's/^# host: //p' "$dropin")
        containerd=$ROOT${host_command%% *}
        config=$(config_in "$host_command")
    else
        containerd=$ROOT$(binary_of containerd.service)
        config=$(config_of containerd.service)
    fi
    [ -n "${containerd#"$ROOT"}" ] || die "cannot tell the cgroup driver of containerd: the host has no containerd.service"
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

# use_containerd gives a side its containerd, and that its config; its containers run on.
use_containerd() { # old|new
    changed=
    use_binary "$1"
    use_config "$1"
    [ -n "$changed" ] || return 0
    sync
    systemctl daemon-reload
    systemctl restart containerd.service || die "containerd does not start for the $1 kubelet"
}

# use_binary: edgecore gets the host's own containerd, as the node agent's goes away with 2k8s-edge.
use_binary() { # old|new
    if [ "$1" = old ]; then have=$dropin want=$ctr/dropin; else have=$ctr/dropin want=$dropin; fi
    [ -e "$have" ] || return 0
    mkdir -p "$(dirname "$want")"
    { cp "$have" "$want.new" && sync && mv -f "$want.new" "$want" && sync; } || die "cannot write ${want#"$ROOT"}"
    rm -f "${have:?}"
    rmdir "$(dirname "$have")" 2>/dev/null || : # not empty
    changed=yes
}

use_config() { # old|new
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
    changed=yes
}

# ---

# save copies what edgecore needs to start: KubeEdge's files may be cleaned up later.
save() {
    fragment=$(show FragmentPath)
    [ -n "$fragment" ] || die "edgecore.service has no unit file"
    binary=$(binary_of edgecore.service)
    [ -n "$binary" ] || die "edgecore.service does not tell its binary"
    config=$(edgecore_config)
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

# try_host tries the token, and whether containerd is new enough, with edgecore still at work.
try_host() { # <kubelet version>
    hub_url=$(value HUB_URL "$files/values")
    try "this host cannot join" "$files/values" "$kube_api" check --hub-url="$hub_url" --hub-ca="$files/hub-ca.crt" \
        --cert=/nonexistent --key=/nonexistent --bootstrap-token-file="$token_file" --for-kubelet="$1"
}

convert() { # <until> <kubelet version>
    is_active edgecore.service || die "edgecore does not run on this host"
    kube_api=$(value KUBE_API "$files/values")
    try_host "$2"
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
    phase stopped
    forget
    use_containerd new
    phase join
    JOIN_TIMEOUT=$(seconds_left "$1")
    export JOIN_TIMEOUT
    try "join" "$files/values" sh "$files/join.sh" -f "$files/values"
    left=$(seconds_left "$1")
    phase ready
    try "the node does not become Ready" "$files/values" "$kube_api" check --wait-for-node --ready-as="$2" --hub-url="$hub_url" --timeout="${left}s"
    : >"$converted.new"
    sync
    mv -f "$converted.new" "$converted"
    sync
}

revert() { # <until>
    plan_containerd_back
    env=$ROOT/opt/2k8s-edge/etc/node.env
    : >"$ROOT$run/to-kubeedge"
    restore
    put_guards
    systemctl enable --quiet edgecore.service || die "cannot enable edgecore"
    stop_new
    phase stopped
    forget
    use_containerd old
    phase join
    systemctl start edgecore.service || die "edgecore does not start"
    left=$(seconds_left "$1")
    phase ready
    # Not through edgecore's own API: that needs a token.
    try "the node does not become Ready" "$env" "$files/2k8s-kube-api" check --wait-for-node --direct --ready-as='*-kubeedge-*' \
        --hub-url="$(value HUB_URL "$env")" --timeout="${left}s"
    rm -f "$converted"
    sync
}

switch() { # 2k8s-edge|kubeedge <until> [<kubelet version>]
    rm -rf "${ROOT}${run:?}"
    rm -f "$reason"
    mkdir -p "$ROOT$run"
    phase prepare
    : >"$begun"
    to=$1
    shift
    if [ "$to" = kubeedge ]; then revert "$@"; else convert "$@"; fi
}

# settle runs after switch, however that ended, and sees to the side that "converted" names.
settle() {
    asked="to-kubeedge"
    [ ! -e "$converted" ] || asked="to-2k8s-edge"
    outcome=ok
    [ -e "$ROOT$run/$asked" ] || outcome=$(cat "$reason" 2>/dev/null) || outcome="the switch was ended: ${SERVICE_RESULT:-unknown}"
    mkdir -p "$ROOT$run" # else the unit's end before its first command
    phase settle
    [ "$outcome" = ok ] || phase back
    if [ -e "$ROOT$run/to-2k8s-edge" ] || [ -e "$ROOT$run/to-kubeedge" ]; then
        if [ -e "$converted" ]; then
            settle_new
        else
            settle_edgecore
        fi
    elif [ ! -e "$converted" ]; then
        old_containerd # nothing was changed but the plan for it
    fi
    printf '%s\n' "$outcome" >"$result.new"
    mv -f "$result.new" "$result"
    rm -rf "${files:?}" "${cached:?}" "${token_file:?}" "${ROOT}${run:?}"
    rm -f "$reason"
    sync
}

# unsteady adds to the result that a unit does not run on.
unsteady() {
    [ "$outcome" != ok ] || outcome="the host was switched"
    outcome="$outcome; $* does not keep running"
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

# drop_own takes away what the DaemonSets of the new node have made: containerd would go on with this network.
drop_own() {
    [ ! -e "$own-cni" ] || rm -f "$cni" "$own-cni"
    [ ! -e "$own-dns" ] || {
        ip link delete dummy-edge-dns 2>/dev/null || :
        rm -f "$own-dns"
    }
}

settle_edgecore() {
    if [ -e "$ROOT$run/to-2k8s-edge" ]; then
        log "going back to edgecore"
        (stop_new) || :
        rm -f "$ROOT$run/to-2k8s-edge"
        forget
    fi
    old_containerd
    drop_own
    start_steady edgecore.service || unsteady edgecore
    (clean_new) || :
    # shellcheck disable=SC2086
    drop_guards edgecore.service $new_units
}

src=$(cd -- "$(dirname -- "$0")" && pwd)
case ${1:-} in
switch | settle | recover)
    exec 2>>"$ROOT$dir/log" >&2
    "$@"
    exit
    ;;
esac
exec 3>&1 >&2 # a trap runs with the redirections of what it interrupts
trap at_exit EXIT
trap 'exit 1' HUP INT TERM
[ -n "$ROOT" ] || [ "$(id -u)" = 0 ] || refuse "convert.sh must run as root"
case ${1:-} in
check | start) begin "$@" ;;
status)
    wait=0
    [ $# = 1 ] || { [ $# = 3 ] && [ "$2" = --wait ] && wait=$3; } || usage
    case $wait in '' | *[!0-9]*) usage ;; esac
    end=$(($(date +%s) + wait))
    until ended || [ "$(date +%s)" -ge "$end" ]; do sleep 2; done
    status
    ;;
*) usage ;;
esac
