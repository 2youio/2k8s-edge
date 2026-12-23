#!/bin/sh
# Gives one 2k8s-edge node the versions of a build with kubectl, and waits until it runs them.
#
#   upgrade-node.sh --node <name> --build <build> --kubelet <version> --kube-api <version> [--id <id>]
#       [--containerd <version|host>] [--runc <version|host>]
#       [--drain] [--evict-daemonsets <taint key>] [--drain-timeout 10m] [--node-timeout 20m] [--settle 30s]
#       [--host-step <revision>] [--host-step-template <namespace>/<name>] [--repair | --no-wait]
#   upgrade-node.sh release --node <name> --id <id>     takes off the cordon and the taint of a run that was killed
#
# Exit codes: 0 done, 1 unknown, 2 refused and nothing changed, 3 failed and back on the versions of before,
# 4 not ended: the node may still be at work, 5 not reachable and nothing changed. stdout has state=, node=,
# id= and reason=. It can be stopped at any point and run again. See docs/releases.md.
# shellcheck disable=SC2329 # change and the traps call the functions
set -eu
umask 077

namespace=2k8s-edge
poll=${UPGRADE_TEST_POLL:-5}
ready_grace=${UPGRADE_TEST_GRACE:-30}  # for a DaemonSet's pod that may just be starting again
return_grace=${UPGRADE_TEST_GRACE:-60} # for a DaemonSet to make its pod, and for a new node to be seen
back_grace=${UPGRADE_TEST_GRACE:-360}  # for the tunnel of a node at work: longer than its way back takes
not_ready=:not-ready                   # marks a DaemonSet that is not waited for later

log() { echo "upgrade-node: $*" >&2; }
told=
tell() { # logs what has changed
    [ "$*" = "$told" ] || log "$*"
    told=$*
}
one_line() { tr -s '[:space:][:cntrl:]' ' ' | sed 's/ $//' | cut -c 1-1000; }

# kubectl_error prints why the last call failed, without the log lines of kubectl's libraries.
kubectl_error() { sed '/^E[0-9]\{4\} /d' "$tmp/err" | one_line; }

name='' id='' said='' tmp='' child=''
say() { # <exit code> <state> <reason>
    said=$1
    printf 'state=%s\nnode=%s\nid=%s\nreason=%s\n' "$2" "$name" "$id" "$(printf %s "$3" | one_line)" >&3
    exit "$1"
}
refuse() { say 2 refused "$*"; }

at_exit() {
    code=$?
    [ -z "$tmp" ] || rm -rf "${tmp:?}"
    [ -z "$said" ] || exit "$said"
    [ "$code" != 0 ] || code=1
    printf 'state=unknown\nnode=%s\nid=%s\nreason=upgrade-node.sh ended unexpectedly, see its log on stderr\n' "$name" "$id" >&3
    exit 1
}

# --- options ---

usage() {
    sed -n '4,8s/^# *//p' "$0" >&2
    refuse "${*:-wrong options}"
}
seconds() { # <option> <duration>: sets $time
    case $2 in
    *[!0-9smh]* | '' | [smh]* | *[smh]?* | 0[0-9]*) usage "$1: $2 is not a time such as 90s, 10m or 1h" ;;
    *m) time=$((${2%m} * 60)) ;;
    *h) time=$((${2%h} * 3600)) ;;
    *) time=${2%s} ;;
    esac
}
check_word() { # <option> <value> <longest>: a version, a build or the like
    case $2 in '' | [!A-Za-z0-9]* | *[!A-Za-z0-9._+-]*) usage "$1: '$2' is not a version or name" ;; esac
    [ "${#2}" -le "$3" ] || usage "$1 is longer than $3"
}

check_runtime() { # <option> <version>
    [ "$2" = host ] || printf '%s\n' "$2" | grep -Eqx '[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?' ||
        usage "$1: '$2' is neither a version such as 2.3.8 nor \"host\""
}

command=upgrade
build='' kubelet='' kube_api='' containerd='' runc='' drain='' taint='' step='' template=2k8s-edge-host/host-step repair='' no_wait=''
drain_timeout=600 node_timeout=1200 settle=30

options() {
    if [ "${1:-}" = release ]; then
        command=release
        shift
    fi
    while [ $# -gt 0 ]; do
        case $1 in
        --drain) drain=yes ;;
        --repair) repair=yes ;;
        --no-wait) no_wait=yes ;;
        --*)
            [ $# -ge 2 ] || usage "$1 needs a value"
            case $1 in
            --node) name=$2 ;;
            --id) id=$2 ;;
            --build) build=$2 ;;
            --kubelet) kubelet=$2 ;;
            --kube-api) kube_api=$2 ;;
            --containerd)
                check_runtime "$1" "$2"
                containerd=$2
                ;;
            --runc)
                check_runtime "$1" "$2"
                runc=$2
                ;;
            --evict-daemonsets) taint=$2 ;;
            --drain-timeout)
                seconds "$1" "$2"
                [ "$time" -gt 0 ] || usage "$1 must be more than 0"
                drain_timeout=$time
                ;;
            --node-timeout)
                seconds "$1" "$2"
                [ "$time" -gt 0 ] || usage "$1 must be more than 0"
                node_timeout=$time
                ;;
            --settle)
                seconds "$1" "$2"
                settle=$time
                ;;
            --host-step) step=$2 ;;
            --host-step-template) template=$2 ;;
            *) usage "unknown option $1" ;;
            esac
            shift
            ;;
        *) usage "unknown argument $1" ;;
        esac
        shift
    done
    case $name in '' | *[!a-z0-9.-]* | -*) usage "--node must be the name of a Node" ;; esac
    [ -n "$id" ] || [ "$command" = release ] || id=$(date +%s)-$$
    case $id in '' | *[!A-Za-z0-9._:/-]*) usage "--id must be 1 to 128 of A-Z a-z 0-9 . _ : / -" ;; esac
    [ "${#id}" -le 128 ] || usage "--id must be 1 to 128 of A-Z a-z 0-9 . _ : / -"
    [ "$command" = upgrade ] || return 0
    check_word --build "$build" 63 # it becomes a label
    check_word --kubelet "$kubelet" 64
    check_word --kube-api "$kube_api" 64
    [ -z "$step" ] || check_word --host-step "$step" 63
    case $template in *[!a-z0-9./-]* | */*/* | /* | */ | "${template%/*}") usage "--host-step-template must be <namespace>/<name>" ;; esac
    if [ -n "$taint" ]; then
        case $taint in *[!A-Za-z0-9._/-]* | */*/* | [!A-Za-z0-9]* | *[!A-Za-z0-9]) usage "--evict-daemonsets must be the key of a taint" ;; esac
        [ -n "$drain" ] || usage "--evict-daemonsets needs --drain: its taint would take off all pods at once"
    fi
    if [ -n "$containerd$runc" ]; then
        [ -n "$taint" ] || usage "--containerd and --runc need --drain and --evict-daemonsets"
        [ -z "$repair" ] || usage "--repair does not go with --containerd and --runc: it takes no pods off"
    fi
    if [ -n "$no_wait" ] && [ -n "$repair$drain$step" ]; then
        usage "--no-wait goes with none of --repair, --drain and --host-step"
    fi
}

# --- the Node ---

k() { kubectl --request-timeout=30s "$@"; }

# run runs a command that may take long, so that a signal is not left waiting for it.
run() {
    "$@" &
    child=$!
    wait "$child" && code=0 || code=$?
    child=
    return "$code"
}
nap() { run sleep "$1"; }
now() { date +%s; }

# What a node or its kubelet has written gets quotes, so that no value can look like another line.
# shellcheck disable=SC2016 # a Go template; "or" stands in for a map that is not there
node_template() {
    printf '%s' '{{define "q"}}{{if .}}{{printf "%q" .}}{{end}}{{"\n"}}{{end -}}
{{$l := or .metadata.labels .metadata}}{{$a := or .metadata.annotations .metadata -}}
uid={{template "q" .metadata.uid}}rv={{template "q" .metadata.resourceVersion -}}
cordoned={{if .spec.unschedulable}}yes{{end}}
arch={{template "q" .status.nodeInfo.architecture -}}
agent={{template "q" index $l "capability.2you.io/edge-agent" -}}
build={{template "q" index $l "2you.io/version" -}}
step={{template "q" index $l "edge.2you.io.node-restriction.kubernetes.io/host-step" -}}
cordon={{template "q" index $a "2you.io/upgrade-cordon" -}}
target={{template "q" index $a "edge.2you.io/target-version" -}}
version={{template "q" index $a "edge.2you.io/version" -}}
failed={{template "q" index $a "edge.2you.io/failed-target" -}}
before={{template "q" index $a "edge.2you.io/version-before" -}}
daemonsets={{template "q" index $a "'"$taint"'-daemonsets" -}}
{{range .status.conditions -}}
{{if eq .type "Ready"}}ready={{template "q" .status}}{{end -}}
{{if eq .type "EdgeConnected"}}connected={{template "q" .status}}{{end -}}
{{if eq .type "EdgeSoftwareCurrent"}}software={{template "q" printf "%v: %v" .reason .message}}{{end -}}
{{end -}}
{{range $k, $v := .metadata.annotations}}annotation={{$k}}
{{end}}{{range .spec.taints}}taint={{.key}} {{.effect}} {{or .value "-"}} {{or .timeAdded "-"}}
{{end}}'
}

err=
# read_node reads the Node into $node, for v; or it has why not in $err.
read_node() {
    if node=$(k get node "$name" -o go-template="$(node_template)" 2>"$tmp/err"); then
        return 0
    fi
    err=$(kubectl_error)
    return 1
}

# v prints a value of the Node.
v() { printf '%s\n' "$node" | sed -n '/^'"$1"'=/{s/^[^=]*=//;s/^"\(.*\)"$/\1/;s/\\n/ /g;s/\\\(["\\]\)/\1/g;p;q;}'; }

# field prints a field of a JSON object, but only one that can do no harm in a patch.
field() { printf '%s\n' "$2" | sed -n 's/.*"'"$1"'" *: *"\([A-Za-z0-9._:/+-]*\)".*/\1/p'; }

# versions_of prints the four versions in a JSON object, "-" for one that is not named.
versions_of() {
    for c in kubelet kubeApi containerd runc; do
        found=$(field "$c" "$1")
        printf '%s ' "${found:--}"
    done
}
is_wanted() { [ "$(versions_of "$1")" = "$(versions_of "$(new_target)")" ]; }
# runs: the node has reported all that a target names.
runs() { # <target>
    have=$(v version)
    for c in kubelet kubeApi containerd runc; do
        want=$(field "$c" "$1")
        case $c$want in containerd | runc) continue ;; esac # not named
        [ "$(field "$c" "$have")" = "$want" ] || return 1
    done
}
# is_current: the node runs the versions, and nothing asks it for others.
is_current() { runs "$(new_target)" && { [ -z "$(v target)" ] || runs "$(v target)"; }; }
same_target() { [ -n "$1" ] && [ "$(field upgrade "$1") $(field build "$1") $(versions_of "$1")" = "$(field upgrade "$2") $(field build "$2") $(versions_of "$2")" ]; }

# mark is the value of this run's taint: unlike an annotation, a kubelet cannot write one.
mark=
# our_taint prints the value of the taint with the key --evict-daemonsets.
our_taint() { v_taints | awk -v key="$taint" '$1 == key && $2 == "NoExecute" { print $3 }'; }
v_taints() { printf '%s\n' "$node" | sed -n 's/^taint=//p'; }
# taints_without prints the Node's taints in JSON, without the NoExecute ones of some keys or of a value.
taints_without() { # <key>... <value>
    v_taints | awk -v keys="$1" -v value="$2" '
        BEGIN { split(keys, list, " "); for (i in list) off[list[i]] = 1 }
        $2 == "NoExecute" && ($1 in off || $3 == value) { next }
        {
            printf "%s{\"key\":\"%s\",\"effect\":\"%s\"", sep, $1, $2; sep = ","
            if ($3 != "-") printf ",\"value\":\"%s\"", $3
            if ($4 != "-") printf ",\"timeAdded\":\"%s\"", $4
            printf "}"
        }'
}

# change writes the patch that a function prints for the Node as it was just read, if it prints one. A Node
# that someone has changed since is read again.
change() { # <function> [<argument>...]
    last_try=$(($(now) + ${patience:-120}))
    while :; do
        if read_node; then
            still_mine
            patch=$("$@")
            [ -n "$patch" ] || return 0
            # Its UID and resourceVersion make this fail if the Node is another one by now.
            patch="{\"metadata\":{\"uid\":\"$(v uid)\",\"resourceVersion\":\"$(v rv)\"$patch}"
            ! k patch node "$name" --type=merge -p "$patch" >/dev/null 2>"$tmp/err" || return 0
            err=$(kubectl_error)
        fi
        case $err in *'(Forbidden)'* | *'(NotFound)'* | *'(Invalid)'* | *'(BadRequest)'*) return 1 ;; esac
        [ "$(now)" -lt "$last_try" ] || return 1
        case $err in *'(Conflict)'*) nap 1 ;; *) nap "$poll" ;; esac
    done
}

# still_mine ends this run if the Node is another one, or another run has taken it over.
owned='' uid=''
still_mine() {
    if [ -n "$uid" ] && [ "$(v uid)" != "$uid" ]; then
        say 1 unknown "$name is another Node now"
    fi
    [ -z "$owned" ] || [ "$(v cordon)" = "$id" ] || say 4 unfinished "another run has taken over: $(v cordon)"
}

# --- patches, each the rest of one that has begun with the metadata ---

quoted() { printf %s "$1" | sed 's/["\\]/\\&/g'; }

cordon() {
    [ -z "$(v cordoned)" ] || [ -n "$(v cordon)" ] || return 0 # someone else's
    printf ',"annotations":{"2you.io/upgrade-cordon":"%s"}},"spec":{"unschedulable":true}' "$id"
}

clear_daemonsets() { # <list>
    others=$(taints_without "$taint" "")
    printf ',"annotations":{"%s-daemonsets":"%s"}},"spec":{"taints":[%s%s{"key":"%s","value":"%s","effect":"NoExecute"}]}' \
        "$taint" "$1" "$others" "${others:+,}" "$taint" "$mark"
}

had_step() { printf ',"labels":{"edge.2you.io.node-restriction.kubernetes.io/host-step":"%s"}}' "$step"; }

json_versions() { # <kubelet> <kubeApi> <containerd> <runc>
    printf '"kubelet":"%s","kubeApi":"%s"%s' "$1" "$2" "${3:+,\"containerd\":\"$3\"}${4:+,\"runc\":\"$4\"}"
}
new_target() { printf '{"upgrade":"%s","build":"%s",%s}' "$id" "$build" "$(json_versions "$kubelet" "$kube_api" "$containerd" "$runc")"; }

# way_back prints a target with the versions of a JSON object in quotes, if it has both.
way_back() { # <build> <JSON>
    [ -n "$(field kubelet "$2")" ] && [ -n "$(field kubeApi "$2")" ] || return 0
    all_four=$(json_versions "$(field kubelet "$2")" "$(field kubeApi "$2")" "$(field containerd "$2")" "$(field runc "$2")")
    all_four="{\"build\":\"$1\",$all_four}" # not below, where the bash 3.2 of macOS would expand the braces
    printf '"%s"' "$(quoted "$all_four")"
}

# note_and_set sets the target, and notes the versions of before. A note that is there stays while the node has
# not reached the target of that run: what it reports may be half of each.
note_and_set() {
    note=
    if [ -z "$(v before)" ] || [ -z "$(v target)" ] || runs "$(v target)"; then
        note=$(way_back "$(v build)" "$(v version)")
        note=${note:+,\"edge.2you.io/version-before\":$note}
    fi
    printf ',"annotations":{"edge.2you.io/target-version":"%s"%s}}' "$(quoted "$(new_target)")" "$note"
}

let_back() {
    [ -n "$(our_taint)" ] || return 0
    printf '},"spec":{"taints":[%s]}' "$(taints_without "$taint" "$mark")"
}

# let_go takes off the cordon and the taint; what else depends on how the run has ended.
let_go() { # done|failed|stopped
    annotations='' labels='' spec=''
    cordon=$(v cordon)
    # Once it is done, a cordon and a taint of any run go.
    if [ -n "$cordon" ] && { [ "$cordon" = "$id" ] || [ "$1" = "done" ]; }; then
        annotations=',"2you.io/upgrade-cordon":null'
        spec=',"unschedulable":null'
    fi
    keys=$(v_taints | awk -v value="$mark" '$2 == "NoExecute" && $3 == value { print $1 }')
    [ -z "$(v daemonsets)" ] || keys="$keys $taint"
    if [ "$1" = "done" ]; then # with its annotation, which tells it from someone else's
        keys="$keys $(v_taints | awk '$2 == "NoExecute" && $3 ~ /^upgrade-[0-9]+$/ { print $1 }' | while read -r key; do
            ! printf '%s\n' "$node" | grep -qxF "annotation=$key-daemonsets" || echo "$key"
        done)"
    fi
    # shellcheck disable=SC2086 # one word for each
    keys=$(printf '%s\n' $keys | sort -u | tr '\n' ' ' | sed 's/ $//')
    for key in $keys; do
        annotations="$annotations,\"$key-daemonsets\":null"
    done
    [ -z "$keys" ] || spec="$spec,\"taints\":[$(taints_without "$taint $keys" "$mark")]"
    case $1 in
    done)
        labels=",\"labels\":{\"2you.io/version\":\"$build\"}"
        annotations="$annotations,\"edge.2you.io/version-before\":null"
        ;;
    failed)
        old=$(way_back "$(field build "$(v before)")" "$(v before)")
        annotations="$annotations,\"edge.2you.io/target-version\":${old:-null},\"edge.2you.io/version-before\":null"
        ;;
    esac
    [ -n "$annotations$labels$spec" ] || return 0
    printf '%s,"annotations":{%s}},"spec":{%s}' "$labels" "${annotations#,}" "${spec#,}"
}

# --- how a run ends ---

working= # what this run may have changed: "node" before the target is set, and "target" from then on
# give_up ends the run with the cordon and the taint off.
give_up() { # <exit code> <state> <reason> [failed|stopped]
    why=$3
    if [ -n "$working" ]; then
        patience=30
        change let_go "${4:-stopped}" || why="$why; and the cordon and the taint may be left: $err"
    fi
    say "$1" "$2" "$why"
}
fail() { give_up 3 failed "$*"; }

stop() {
    trap '' HUP INT TERM
    [ -z "$child" ] || kill "$child" 2>/dev/null || :
    if [ "$working" = target ]; then
        give_up 4 unfinished "stopped; the node goes on to its target by itself, or back"
    fi
    give_up 4 unfinished "stopped${job:+; the host step may still run in the Job $job}"
}

# may_try_again ends the run if the last call lacked the right for it.
may_try_again() { # <what>
    case $err in *'(Forbidden)'*) give_up 1 unknown "cannot $1: $err" ;; esac
}

must_change() { change "$@" || give_up 1 unknown "cannot change the Node: $err"; }

# --- steps ---

has_sum() { # <file>
    printf '%s\n' "$sums" | awk -v f="$1" '$2 == f { n++ } END { exit n != 1 }'
}

look() {
    if ! read_node; then
        case $err in *'(NotFound)'*) refuse "there is no Node $name" ;; esac
        say 1 unknown "cannot read the Node: $err"
    fi
    uid=$(v uid)
    [ "$(v agent)" = 2k8s-edge ] || refuse "$name is not a 2k8s-edge node"
    if [ "$command" = release ]; then return; fi

    sums=$(k -n "$namespace" get configmap edge-artifacts -o go-template="{{range \$b, \$sums := .data}}{{if eq \$b \"$build\"}}{{\$sums}}{{end}}{{end}}" 2>"$tmp/err") ||
        say 1 unknown "cannot read ConfigMap $namespace/edge-artifacts: $(kubectl_error)"
    [ -n "$sums" ] || refuse "ConfigMap $namespace/edge-artifacts has no build $build"
    for f in "kubelet-$kubelet" "2k8s-kube-api-$kube_api" ${containerd:+"containerd-$containerd"} ${runc:+"runc-$runc"}; do
        case $f in containerd-host | runc-host) continue ;; esac
        f=$f-linux-$(v arch)
        case $f in containerd-*) f=$f.tar.gz ;; esac
        has_sum "$f" || refuse "build $build in ConfigMap $namespace/edge-artifacts has no sum for $f"
    done
    [ -z "$containerd$runc" ] || await_report
    if [ -n "$containerd$runc" ] && [ -z "$(field containerd "$(v version)")" ]; then
        refuse "the 2k8s-kube-api of $name cannot change containerd and runc: upgrade it first, without them"
    fi
    if [ -n "$step" ] && [ "$(v step)" != "$step" ]; then
        read_step
    else
        step=
    fi
    ! same_target "$(v failed)" "$(new_target)" ||
        say 3 failed "this --id has failed on the node already: $(v software)"
    if [ -n "$taint" ]; then
        case $(our_taint) in '' | upgrade-*) ;; *) refuse "the node has a taint $taint of someone else" ;; esac
    fi

    # Another run may have been killed with the node on its way: then it need not be Ready now.
    if is_wanted "$(v target)" && [ -n "$(v before)" ] && ! same_target "$(v failed)" "$(v target)"; then
        taken_over=yes
        [ -n "$no_wait" ] || await_tunnel "$back_grace"
        return
    fi
    [ -z "$no_wait" ] || return 0
    if [ -n "$(v connected)" ]; then await_tunnel 0; else await_tunnel "$return_grace"; fi # it has just joined
    if [ "$(v ready)" = True ]; then
        repair=
    elif [ -z "$repair" ]; then
        say 5 unreachable "the node is not Ready"
    fi
}

# await_report gives a new node time to say what it runs.
await_report() {
    end=$(($(now) + return_grace))
    while [ -z "$(v version)" ]; do
        [ "$(now)" -lt "$end" ] || say 5 unreachable "the node has not reported its versions yet"
        tell "waits for the node's versions"
        nap "$poll"
        read_node || :
    done
}

await_tunnel() { # <seconds>
    end=$(($(now) + $1))
    err=
    until [ -z "$err" ] && [ "$(v connected)" = True ]; do
        if [ "$(now)" -ge "$end" ]; then
            [ -z "$err" ] || say 1 unknown "cannot read the Node: $err"
            say 5 unreachable "the node has no tunnel"
        fi
        tell "waits for the node's tunnel${err:+: $err}"
        nap "$poll"
        ! read_node || err=
    done
}

# read_step reads the PodTemplate of the host step, and checks it.
read_step() {
    # shellcheck disable=SC2016
    got=$(k -n "${template%/*}" get podtemplate "${template#*/}" -o go-template='{{$l := or .metadata.labels .metadata}}{{index $l "edge.2you.io/host-step"}}
{{with .template.spec}}{{$s := or .nodeSelector .}}{{if ne (printf "%v" .restartPolicy) "Never"}}restartPolicy must be Never{{"\n"}}{{end -}}
{{if ne (printf "%v" .automountServiceAccountToken) "false"}}automountServiceAccountToken must be false{{"\n"}}{{end -}}
{{if ne (printf "%v" (index $s "capability.2you.io/edge-agent")) "2k8s-edge"}}nodeSelector must have capability.2you.io/edge-agent: 2k8s-edge{{"\n"}}{{end -}}
{{if or .nodeName .tolerations .priorityClassName .activeDeadlineSeconds}}nodeName, tolerations, priorityClassName and activeDeadlineSeconds are set by the script{{"\n"}}{{end -}}
{{if or .priority .preemptionPolicy .schedulingGates}}priority, preemptionPolicy and schedulingGates do not go with a pod that is pinned to its node{{"\n"}}{{end}}{{end}}' 2>"$tmp/err") || {
        problem=$(kubectl_error)
        case $problem in *'(NotFound)'*) refuse "there is no PodTemplate $template" ;; esac
        say 1 unknown "cannot read PodTemplate $template: $problem"
    }
    revision=$(printf '%s\n' "$got" | sed -n 1p)
    [ "$revision" = "$step" ] || refuse "PodTemplate $template is of revision $revision, not $step"
    problem=$(printf '%s\n' "$got" | sed -n 2p)
    [ -z "$problem" ] || refuse "PodTemplate $template: $problem"
}

drain_node() {
    log "drains the node"
    run kubectl drain "$name" --ignore-daemonsets --delete-emptydir-data --timeout="${drain_timeout}s" >&2 2>"$tmp/drain" && code=0 || code=$?
    cat "$tmp/drain" >&2
    [ "$code" = 0 ] || fail "drain: $(grep -v -i '^warning' "$tmp/drain" | tail -n 5 | one_line)"
}

# pods lists those at work on the node: <namespace>/<name> <its DaemonSet or -> ready|not-ready stays|leaves|static
# "stays" is one that tolerates the taint for good.
# shellcheck disable=SC2016
pods() {
    k get pods -A --chunk-size=0 --field-selector "spec.nodeName=$name" -o go-template='{{range .items}}{{if and (ne .status.phase "Succeeded") (ne .status.phase "Failed") -}}
{{$ds := "-"}}{{range .metadata.ownerReferences}}{{if and .controller (eq .kind "DaemonSet")}}{{$ds = .name}}{{end}}{{end -}}
{{$ready := "not-ready"}}{{range .status.conditions}}{{if and (eq .type "Ready") (eq .status "True")}}{{$ready = "ready"}}{{end}}{{end -}}
{{if .metadata.deletionTimestamp}}{{$ready = "not-ready"}}{{end -}}
{{$goes := "leaves"}}{{$a := or .metadata.annotations .metadata}}{{if index $a "kubernetes.io/config.mirror"}}{{$goes = "static"}}{{end -}}
{{range .spec.tolerations -}}
{{$key := or .key ""}}{{$effect := or .effect "NoExecute"}}{{$exists := eq (printf "%v" .operator) "Exists" -}}
{{if and (eq (printf "%v" .tolerationSeconds) "<nil>") (eq $effect "NoExecute") (or (and $exists (eq $key "")) (and $exists (eq $key "'"$taint"'")) (and (eq $key "'"$taint"'") (eq (printf "%v" .value) "'"$mark"'"))) -}}
{{$goes = "stays"}}{{end}}{{end -}}
{{.metadata.namespace}}/{{.metadata.name}} {{if eq $ds "-"}}-{{else}}{{.metadata.namespace}}/{{$ds}}{{end}} {{$ready}} {{$goes}}
{{end}}{{end}}' >"$tmp/pods" 2>"$tmp/err" || {
        err=$(kubectl_error)
        may_try_again "list the pods of the node"
        return 1
    }
}
names() { tr '\n' ' ' | sed 's/ $//; s/ /, /g'; }

evict_daemonsets() {
    if pods && grep -q ' static$' "$tmp/pods"; then
        fail "the static pod $(awk '$4 == "static" { print $1; exit }' "$tmp/pods") does not tolerate the taint $taint"
    fi
    listed=$(v daemonsets | tr ',' '\n') # by a run that was killed: they were Ready then
    end=$(($(now) + ready_grace))
    if [ -z "$(our_taint)" ]; then
        while :; do
            if pods; then
                broken=$(awk '$4 == "leaves" && $2 != "-" && $3 != "ready" { print $2 }' "$tmp/pods" | while read -r ds; do
                    printf '%s\n' "$listed" | grep -qxF "$ds" || echo "$ds"
                done)
                [ -n "$broken" ] && [ "$(now)" -lt "$end" ] || break
                tell "gives DaemonSets ${ready_grace}s to be Ready: $(echo "$broken" | names)"
            elif [ "$(now)" -ge "$end" ]; then
                fail "cannot list the pods of the node: $err"
            fi
            nap "$poll"
        done
        [ -z "$broken" ] || log "not Ready now, so not waited for later: $(echo "$broken" | names)"
        listed=$(awk '$4 == "leaves" && $2 != "-" { print $2 }' "$tmp/pods" | sort -u | while read -r ds; do
            if printf '%s\n' "$broken" | grep -qxF "$ds"; then echo "$ds$not_ready"; else echo "$ds"; fi
        done)
    fi
    must_change clear_daemonsets "$(printf '%s\n' "$listed" | sed '/^$/d' | tr '\n' ',' | sed 's/,$//')"
    end=$(($(now) + drain_timeout))
    while :; do
        left=$err
        if pods; then
            left=$(awk '$4 == "leaves" { print $1 }' "$tmp/pods" | names)
            [ -n "$left" ] || return 0
        fi
        [ "$(now)" -lt "$end" ] || fail "pods left ${drain_timeout}s after the taint $taint: $left"
        tell "waits for pods to leave: $left"
        nap "$poll"
    done
}

job=
# jobs lists the Jobs of host steps on the node: <name> active|succeeded|failed <revision> <id>
# shellcheck disable=SC2016
jobs() {
    k -n "${template%/*}" get jobs -l "edge.2you.io/host-step-node=$name" -o go-template='{{range .items -}}
{{$state := "active"}}{{range .status.conditions}}{{if eq .status "True"}}{{if eq .type "Complete"}}{{$state = "succeeded"}}{{end}}{{if eq .type "Failed"}}{{$state = "failed"}}{{end}}{{end}}{{end -}}
{{$a := or .metadata.annotations .metadata}}{{$p := or .spec.template.metadata.annotations .metadata -}}
{{.metadata.name}} {{$state}} {{or (index $p "edge.2you.io/host-step") "-"}} {{or (index $a "edge.2you.io/upgrade-id") "-"}}
{{end}}' 2>"$tmp/err"
}

make_job() {
    spec=$(k -n "${template%/*}" get podtemplate "${template#*/}" -o jsonpath='{.template.spec}' 2>"$tmp/err") || return 1
    until=$(($(now) + node_timeout))
    job="host-step-$(printf %s "$uid" | cksum | cut -d ' ' -f 1)-$(now)"
    labels="\"edge.2you.io/host-step-node\":\"$name\""
    k create --validate=ignore -f - >/dev/null 2>"$tmp/err" <<END || k -n "${template%/*}" get job "$job" >/dev/null 2>&1
{"apiVersion": "batch/v1", "kind": "Job",
 "metadata": {"name": "$job", "namespace": "${template%/*}", "labels": {$labels}, "annotations": {"edge.2you.io/upgrade-id": "$id"}},
 "spec": {"backoffLimit": 0, "parallelism": 1, "completions": 1, "activeDeadlineSeconds": $node_timeout, "ttlSecondsAfterFinished": 3600,
  "template": {"metadata": {"labels": {$labels}, "annotations": {"edge.2you.io/build": "$build", "edge.2you.io/host-step": "$step",
    "edge.2you.io/kubelet-version": "$kubelet", "edge.2you.io/kube-api-version": "$kube_api", "edge.2you.io/deadline": "$until"}},
   "spec": {"nodeName": "$name", "priorityClassName": "system-node-critical", "tolerations": [{"operator": "Exists"}],
    "activeDeadlineSeconds": $node_timeout, ${spec#?}}}}
END
}

# job_detail prints what a container that failed has left, or why the pod does not run.
# shellcheck disable=SC2016
job_detail() {
    k -n "${template%/*}" get pods -l "job-name=$1" -o go-template='{{range .items -}}
{{range .status.initContainerStatuses}}{{template "c" .}}{{end}}{{range .status.containerStatuses}}{{template "c" .}}{{end -}}
{{if .status.reason}}b={{printf "%q" (printf "%v: %v" .status.reason (or .status.message "-"))}}{{"\n"}}{{end}}{{end -}}
{{define "c"}}{{with .state.terminated}}{{if .exitCode}}{{if .message}}a={{printf "%q" .message}}{{"\n"}}{{end}}{{end}}{{end -}}
{{with .state.waiting}}{{if ne (printf "%v" .reason) "PodInitializing"}}c={{printf "%q" (printf "%v: %v" .reason (or .message "-"))}}{{"\n"}}{{end}}{{end}}{{end}}' 2>/dev/null |
        sort | sed -n '1{s/^.="//;s/\(\\n\)*"$//;s/\\\(["\\]\)/\1/g;s/: -$//;s/\\n/; /g;p;}' | awk '{ print substr($0, length($0) > 600 ? length($0) - 599 : 1) }'
}

host_step() {
    end=$(($(now) + node_timeout + 60))
    # One of another run may still be at work: two at a time could spoil the host.
    while :; do
        if all=$(jobs); then
            job=$(printf '%s\n' "$all" | awk '$2 == "active" { print $1; exit }')
            [ -n "$job" ] || job=$(printf '%s\n' "$all" | awk -v r="$step" -v id="$id" '$2 == "succeeded" && $3 == r && $4 == id { print $1; exit }')
            [ -z "$job" ] || log "takes over the Job $job"
            break
        fi
        err=$(kubectl_error)
        may_try_again "list the Jobs of host steps"
        [ "$(now)" -lt "$end" ] || fail "host step: $err"
        nap "$poll"
    done
    if [ -z "$job" ]; then
        log "host step $step"
        make_job || {
            job=
            fail "host step: its Job cannot be made: $(kubectl_error)"
        }
    fi
    detail=
    while :; do
        if all=$(jobs); then
            line=$(printf '%s\n' "$all" | awk -v j="$job" '$1 == j')
            case $line in
            "$job succeeded $step "*) break ;;
            *' active '* | "$job failed $step "*)
                more=$(job_detail "$job")
                detail=${more:-$detail}
                ;;
            esac
            case $line in
            "$job failed $step "*)
                failed_job=$job job=
                fail "host step: ${detail:-the Job $failed_job has failed}"
                ;;
            '')
                job=
                fail "host step: its Job is gone${detail:+: $detail}"
                ;;
            *' succeeded '* | *' failed '*) # it was another step
                host_step
                return
                ;;
            esac
        fi
        [ "$(now)" -lt "$end" ] || give_up 4 unfinished "host step: the Job $job has not ended${detail:+: $detail}"
        tell "waits for the host step${detail:+: $detail}"
        nap "$poll"
    done
    job=
    must_change had_step
    step=
}

wanted() { echo "kubelet $kubelet and 2k8s-kube-api $kube_api${containerd:+, containerd $containerd}${runc:+, runc $runc}"; }

await_target() {
    end=$(($(now) + node_timeout))
    while :; do
        state=$err
        if read_node; then
            still_mine
            if is_current && [ "$(v ready)" = True ]; then return; fi
            state=$(v software)
            if same_target "$(v failed)" "$(v target)"; then
                give_up 3 failed "${state:-the node agent could not install the target}" failed
            fi
        fi
        [ "$(now)" -lt "$end" ] || give_up 4 unfinished "the node is not Ready on $(wanted) after ${node_timeout}s: $state"
        tell "waits for $(wanted): $state"
        nap "$poll"
    done
}

# bring_back waits until the DaemonSets that were Ready are so again, and stay so for a while.
bring_back() {
    listed=$(v daemonsets | tr ',' '\n' | sed "/$not_ready\$/d; /^\$/d")
    must_change let_back
    begin=$(now)
    since=
    while [ -n "$listed" ]; do
        missing=$err
        if pods; then
            missing=$(printf '%s\n' "$listed" | while read -r ds; do
                awk -v ds="$ds" '$2 == ds { made = 1 } $2 == ds && $3 == "ready" { ready = 1 } END { exit ready ? 0 : made ? 1 : 2 }' "$tmp/pods" && got=0 || got=$?
                case $got in
                (1) echo "$ds" ;; # with both parentheses, for the bash 3.2 of macOS
                (2) if [ $(($(now) - begin)) -lt "$return_grace" ]; then echo "$ds"; else log "DaemonSet $ds has no pod on the node now"; fi ;;
                esac
            done | names)
            if [ -z "$missing" ]; then
                since=${since:-$(now)}
                [ $(($(now) - since)) -lt "$settle" ] || return 0
            fi
        fi
        if [ -n "$missing" ]; then
            since=
            [ $(($(now) - begin)) -lt "$node_timeout" ] ||
                give_up 4 unfinished "the node has its versions, but its DaemonSets are not Ready again after ${node_timeout}s: $missing"
        fi
        tell "${missing:+waits for DaemonSets: $missing}${since:+waits ${settle}s for the DaemonSets to settle}"
        nap "$poll"
    done
}

upgrade() {
    taken_over=
    look
    if [ -n "$no_wait" ]; then
        if is_current; then
            must_change let_go "done"
            say 0 "done" "the node has these versions already"
        fi
        working=target
        [ -n "$taken_over" ] || change note_and_set || say 1 unknown "cannot change the Node: $err"
        say 4 unfinished "the target is set, and the node agent installs it"
    fi
    changes=yes
    if [ -z "$taken_over" ] && is_current; then
        changes=
    fi
    if [ -n "$changes$step$repair" ]; then
        working=node
        [ -z "$taken_over" ] || working=target
        must_change cordon
        read_node || :
        [ "$(v cordon)" != "$id" ] || owned=yes
    fi
    if [ -n "$changes" ] && [ -z "$repair$taken_over" ]; then
        if [ -n "$drain" ]; then drain_node; fi
        if [ -n "$taint" ]; then evict_daemonsets; fi
    fi
    if [ -n "$step" ] && [ -z "$repair$taken_over" ]; then host_step; fi
    if [ -n "$changes" ] && [ -z "$taken_over" ]; then
        log "sets the target: $(new_target)"
        working=target
        must_change note_and_set
    fi
    if [ -n "$changes$repair" ]; then await_target; fi
    if [ -n "$step" ]; then host_step; fi # on a node that was not Ready before
    working=target
    read_node || :
    if [ -n "$taint" ] && [ -n "$(v daemonsets)$(our_taint)" ]; then bring_back; fi
    must_change let_go "done"
    say 0 "done" ""
}

exec 3>&1 >&2 # a trap runs with the redirections of what it interrupts
trap at_exit EXIT
trap stop HUP INT TERM
options "$@"
tmp=$(mktemp -d)
mark=upgrade-$(printf %s "$id" | cksum | cut -d ' ' -f 1)
if [ "$command" = release ]; then
    look
    change let_go stopped || say 1 unknown "cannot change the Node: $err"
    say 0 "done" ""
fi
upgrade
