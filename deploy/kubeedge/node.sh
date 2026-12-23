#!/bin/sh
# Changes the Node of a host that convert.sh switches between KubeEdge and 2k8s-edge, with kubectl.
#
#   node.sh renew     --node <name> --copy <namespace>/<ConfigMap> [--timeout 10m]    a new Node without a podCIDR
#   node.sh 2k8s-edge --node <name> [--labels <a=b,...>] [--taints <a=b:NoSchedule,...>]
#   node.sh kubeedge  --node <name>                                                   the Node of before
#
# Exit codes: 0 done, 1 unknown, 2 refused and nothing changed, 4 not ended: run it again, 5 the node is not
# Ready and nothing was changed. stdout has state=, node= and reason=. It can be stopped at any point and run
# again. See README.md.
# shellcheck disable=SC2329 # change and the traps call the functions
set -eu
umask 077

poll=${NODE_TEST_POLL:-2}
forgotten_for=1 # seconds: an event of the old Node may still be on its way

log() { echo "node: $*" >&2; }
one_line() { tr -s '[:space:][:cntrl:]' ' ' | sed 's/ $//' | cut -c 1-1000; }
# kubectl_error prints why the last call failed, without the log lines of kubectl's libraries.
kubectl_error() { sed '/^E[0-9]\{4\} /d' "$tmp/err" | one_line; }

name='' said='' tmp='' child=''
say() { # <exit code> <state> <reason>
    said=$1
    printf 'state=%s\nnode=%s\nreason=%s\n' "$2" "$name" "$(printf %s "$3" | one_line)" >&3
    exit "$1"
}
refuse() { say 2 refused "$*"; }
at_exit() {
    code=$?
    [ -z "$tmp" ] || rm -rf "${tmp:?}"
    [ -z "$said" ] || exit "$said"
    [ "$code" != 0 ] || code=1
    printf 'state=unknown\nnode=%s\nreason=node.sh ended unexpectedly, see its log on stderr\n' "$name" >&3
    exit 1
}
changed= # this run may have changed something
unfinished() {
    [ -n "$changed" ] || say 4 unfinished "$1; nothing was changed"
    [ -n "$copy" ] || say 4 unfinished "$1; run it again"
    say 4 unfinished "$1; run it again: ConfigMap $copy has the Node until the new one is there"
}
stop() {
    trap '' HUP INT TERM
    [ -z "$child" ] || kill "$child" 2>/dev/null || :
    unfinished "stopped"
}
usage() {
    sed -n '4,6s/^# *//p' "$0" >&2
    refuse "${*:-wrong options}"
}

k() { kubectl --request-timeout=30s "$@"; }
now() { date +%s; }
nap() {
    sleep "$1" &
    child=$!
    wait "$child" || :
    child=
}
quoted() { printf %s "$1" | sed 's/["\\]/\\&/g'; }

# --- the Node ---

# What a node or its kubelet has written gets quotes, so that no value can look like another line.
# shellcheck disable=SC2016 # a Go template; "or" stands in for a map that is not there
node_template='{{define "q"}}{{if .}}{{printf "%q" .}}{{end}}{{"\n"}}{{end -}}
{{$l := or .metadata.labels .metadata}}{{$a := or .metadata.annotations .metadata -}}
uid={{template "q" .metadata.uid}}rv={{template "q" .metadata.resourceVersion -}}
finalizers={{if .metadata.finalizers}}yes{{end}}
kubelet={{template "q" .status.nodeInfo.kubeletVersion -}}
cidr={{template "q" .spec.podCIDR -}}
agent={{template "q" index $l "capability.2you.io/edge-agent" -}}
build={{template "q" index $l "2you.io/version" -}}
seal={{template "q" index $l "edge.2you.io.node-restriction.kubernetes.io/conversion" -}}
noted={{template "q" index $l "edge.2you.io.node-restriction.kubernetes.io/pod-cidr" -}}
record={{template "q" index $a "edge.2you.io/conversion" -}}
{{range .spec.podCIDRs}}cidrs={{.}}
{{end}}{{range .status.conditions}}{{if eq .type "Ready"}}ready={{template "q" .status}}{{end}}condition={{template "q" .type}}{{end}}{{range $k, $v := .metadata.annotations}}annotation={{$k}}
{{end}}{{range $k, $v := .metadata.labels}}label={{$k}}={{$v}}
{{end}}{{range .spec.taints}}taint={{.key}} {{.effect}} {{or .value "-"}} {{or .timeAdded "-"}}
{{end}}'

err=
read_node() {
    if node=$(k get node "$name" -o go-template="$node_template" 2>"$tmp/err"); then
        return 0
    fi
    err=$(kubectl_error)
    return 1
}
is_gone() { case $err in *'(NotFound)'*) return 0 ;; esac; return 1; }

all() { printf '%s\n' "$node" | sed -n "s/^$1=//p"; }
v() { all "$1" | sed -n '1{s/^"\(.*\)"$/\1/;s/\\\(["\\]\)/\1/g;p;}'; }
is_kubeedge() { case $(v kubelet) in *-kubeedge-*) return 0 ;; esac; return 1; }
# was_kubeedge: the new kubelet may have written its version already. KubeEdge gives its nodes both roles, which a
# kubelet cannot write; ingress nodes may have the first, and nodes that have joined as 2k8s-edge have only that.
was_kubeedge() { all label | has node-role.kubernetes.io/edge && all label | has node-role.kubernetes.io/agent; }

look() {
    if ! read_node; then
        if is_gone; then refuse "there is no Node $name"; fi
        say 1 unknown "cannot read the Node: $err"
    fi
}

# change writes the patch that a function prints for the Node as it was just read, if it prints one. A Node
# that someone has changed since is read again.
change() { # <function>
    last_try=$(($(now) + 120))
    while :; do
        if read_node; then
            patch=$("$@")
            [ -n "$patch" ] || return 0
            patch="{\"metadata\":{\"uid\":\"$(v uid)\",\"resourceVersion\":\"$(v rv)\"$patch}"
            changed=yes
            ! k patch node "$name" --type=merge -p "$patch" >/dev/null 2>"$tmp/err" || return 0
            err=$(kubectl_error)
        fi
        case $err in
        *'(Forbidden)'* | *'(NotFound)'* | *'(Invalid)'* | *'(BadRequest)'*) say 1 unknown "cannot change the Node: $err" ;;
        *'(Conflict)'*) wait=1 ;;
        *) wait=$poll ;;
        esac
        [ "$(now)" -lt "$last_try" ] || say 1 unknown "cannot change the Node: $err"
        nap "$wait"
    done
}

# --- what a node gets with its new side, and loses on the way back ---

# The record of it is an annotation, which a kubelet can write. A label that it cannot write has its hash: with
# another record a node could have itself any label or taint taken off.
sealed() {
    if command -v sha256sum >/dev/null; then sum=sha256sum; else sum='shasum -a 256'; fi
    printf '%s\n%s' "$name" "$1" | $sum | cut -c 1-40
}
# seal prints that hash. "kubeedge" in its place is what become_kubeedge leaves.
seal() { v seal | sed '/^kubeedge$/d'; }
record() {
    r=$(v record)
    if [ -n "$r" ] && [ "$(v seal)" = "$(sealed "$r")" ]; then echo "$r"; fi
}
record_build() { record | sed -n 's/.*"build":"\([^"]*\)".*/\1/p'; }
record_labels() { record | sed -n 's/.*"labels":{\([^}]*\)}.*/\1/p'; }
record_taints() { record | sed -n 's/.*"taints":\[\([^]]*\)\].*/\1/p'; }

json_taint() { # <key> <effect> <value or -> <timeAdded or ->
    printf '{"key":"%s","effect":"%s"' "$1" "$2"
    [ "$3" = - ] || printf ',"value":"%s"' "$3"
    [ "$4" = - ] || printf ',"timeAdded":"%s"' "$4"
    printf '}'
}
joined() { tr '\n' ',' | sed 's/,$//'; } # lines, with a comma between them
json_taints() { while read -r key effect value added; do json_taint "$key" "$effect" "$value" "$added" && echo; done | joined; }

# has reports whether lines of labels or taints have one with this key.
has() { # <key> [<effect>]
    awk -v key="$1" -v effect="${2:-}" '{ k = $1; if (effect == "") sub(/=.*/, "", k) } k == key && (effect == "" || $2 == effect) { found = 1 } END { exit !found }'
}

become_2k8s_edge() {
    build=$(record_build)
    [ -n "$(record)" ] || build=$(v build)
    had=$(all label)
    set=$(printf '%s\n' "$labels" | tr ',' '\n' | while IFS='=' read -r key value; do # the node's own win
        [ -z "$key" ] || printf '%s\n' "$had" | has "$key" || printf '"%s":"%s"\n' "$key" "$value"
    done | joined)
    old=$(all taint)
    add=$({
        [ "$(v agent)" = 2k8s-edge ] || echo "edge.2you.io/pod-cidr-pending NoSchedule - -"
        printf '%s\n' "$taints" | tr ',' '\n' | while IFS=':' read -r pair effect; do
            # with both parentheses, for the bash 3.2 of macOS
            case $pair in (*=?*) echo "${pair%%=*} $effect ${pair#*=} -" ;; (?*) echo "${pair%=} $effect - -" ;; esac
        done
    } | while read -r key effect rest; do
        printf '%s\n' "$old" | has "$key" "$effect" || echo "$key $effect $rest"
    done)
    [ -n "$set$add" ] || [ "$(v agent)" != 2k8s-edge ] || return 0

    kept=$(record_labels)
    off=$(record_taints)
    new=$(printf '%s\n' "$add" | sed '/^$/d' | json_taints)
    note=$(printf '{"build":"%s","labels":{%s},"taints":[%s]}' "$build" "$kept${kept:+${set:+,}}$set" "$off${off:+${new:+,}}$new")
    printf ',"annotations":{"edge.2you.io/conversion":"%s"}' "$(quoted "$note")"
    printf ',"labels":{%s"capability.2you.io/edge-agent":"2k8s-edge","edge.2you.io.node-restriction.kubernetes.io/conversion":"%s"}}' "$set${set:+,}" "$(sealed "$note")"
    printf ',"spec":{"taints":[%s]}' "$(printf '%s\n' "$old" "$add" | sed '/^$/d' | json_taints)"
}

become_kubeedge() {
    version=
    if [ -n "$(seal)" ]; then
        build=$(record_build)
        version="\"2you.io/version\":${build:+\"}${build:-null}${build:+\"},"
    fi
    had=$(all label)
    gone=$(record_labels | tr ',' '\n' | sed -n 's/^"\([^"]*\)":"\([^"]*\)"$/\1=\2/p' | while read -r label; do
        ! printf '%s\n' "$had" | grep -qxF "$label" || printf '"%s":null\n' "${label%%=*}"
    done | joined)
    drop=$(record_taints | sed 's/},{/}\n{/g' | sed -n 's/^{"key":"\([^"]*\)","effect":"\([^"]*\)".*/\1 \2/p')
    left=$(all taint | while read -r key effect rest; do
        [ "$key" != edge.2you.io/pod-cidr-pending ] || continue
        printf '%s\n' "$drop" | grep -qxF "$key $effect" || echo "$key $effect $rest"
    done | json_taints)
    # A host that fails to go back becomes a 2k8s-edge node again: this lets 2k8s-edge do so until KubeEdge runs it.
    mark=null
    is_kubeedge || mark='"kubeedge"'
    gone="$gone${gone:+,}\"edge.2you.io.node-restriction.kubernetes.io/conversion\":$mark"
    for key in capability.2you.io/edge-agent \
        edge.2you.io.node-restriction.kubernetes.io/host-step edge.2you.io.node-restriction.kubernetes.io/pod-cidr; do
        gone="$gone,\"$key\":null"
    done
    printf ',"labels":{%s%s}' "$version" "$gone"
    # All but the one that both kinds of node have.
    printf ',"annotations":{%s}},"spec":{"taints":[%s]' \
        "$(all annotation | sed -n '/^edge\.2you\.io\/nodegroup$/d; s/^edge\.2you\.io\/.*/"&":null/p' | joined)" "$left"
    cidr=$(v noted | sed 's,_,/,; s/-/:/g')
    if [ -z "$(v cidr)" ] && [ -n "$cidr" ]; then
        printf ',"podCIDR":"%s","podCIDRs":["%s"]' "$cidr" "$cidr"
    fi
    printf '}'
}

# --- a new Node ---

# read_copy reads the ConfigMap, for copied.
read_copy() {
    k -n "${copy%/*}" get configmap "${copy#*/}" -o go-template='{{.data.name}}{{"\n"}}{{.data.uid}}{{"\n"}}{{.data.version}}{{"\n"}}{{.data.uids}}{{"\n"}}{{index .data "node.json"}}{{"\n"}}' >"$tmp/copy" 2>"$tmp/err"
}
copied() { # name|uid|version|uids|node
    case $1 in name) line=1 ;; uid) line=2 ;; version) line=3 ;; uids) line=4 ;; node) line=5 ;; esac
    sed -n "${line}p" "$tmp/copy"
}

# write_copy writes the live Node, without what the new one must not have, and which Nodes KubeEdge must forget.
write_copy() { # create|replace
    # In one read, so that the resourceVersion is that of the rest.
    k get node "$name" -o jsonpath='{.metadata.uid}{"\n"}{.metadata.resourceVersion}{"\n"}{.metadata.labels}{"\n"}{.metadata.annotations}{"\n"}{.metadata.ownerReferences}{"\n"}{.spec.taints}{"\n"}{.spec.unschedulable}{"\n"}{.spec.providerID}{"\n"}{.status}{"\n"}{.spec.podCIDR}{"\n"}' >"$tmp/node" 2>"$tmp/err" || return 1
    part() { sed -n "${1}p" "$tmp/node"; }
    [ "$(part 1)" = "$old_uid" ] || return 1
    old_labels=$(part 3 | sed 's/"edge\.2you\.io\.node-restriction\.kubernetes\.io\/pod-cidr":"[^"]*",\{0,1\}//; s/,}$/}/')
    noted=$(part 10 | sed 's,/,_,; s/:/-/g')
    new_labels="{\"edge.2you.io.node-restriction.kubernetes.io/pod-cidr\":\"$noted\""
    case $old_labels in '' | '{}') new_labels="$new_labels}" ;; *) new_labels="$new_labels,${old_labels#?}" ;; esac
    old_annotations=$(part 4) owners=$(part 5) old_taints=$(part 6) unschedulable=$(part 7) provider=$(part 8) status=$(part 9)
    spec="\"unschedulable\":${unschedulable:-false},\"taints\":${old_taints:-[]}${provider:+,\"providerID\":\"$(quoted "$provider")\"}"
    new="{\"apiVersion\":\"v1\",\"kind\":\"Node\",\"metadata\":{\"name\":\"$name\",\"labels\":$new_labels,\"annotations\":${old_annotations:-{\}},\"ownerReferences\":${owners:-[]}},\"spec\":{$spec},\"status\":${status:-{\}}}"
    printf '{"apiVersion":"v1","kind":"ConfigMap","metadata":{"namespace":"%s","name":"%s"},"data":{"name":"%s","uid":"%s","version":"%s","uids":"%s","node.json":"%s"}}' \
        "${copy%/*}" "${copy#*/}" "$name" "$old_uid" "$(part 2)" "$uids" "$(quoted "$new")" |
        k "$1" --validate=ignore -f - >/dev/null 2>"$tmp/err"
}

delete_node() { # if it is still the one that was read
    printf '{"apiVersion":"v1","kind":"DeleteOptions","preconditions":{"uid":"%s","resourceVersion":"%s"}}' "$(v uid)" "$1" |
        k delete --raw "/api/v1/nodes/$name" -f - >/dev/null 2>"$tmp/err"
}

# forgotten waits a while for KubeEdge to remove its notes about the old Nodes. It does so only while there is no
# Node of the name; with a new one it would end each connection of edgecore for good.
forgotten() {
    since=$(now)
    until=$((since + 10))
    while [ "$(now)" -lt "$until" ]; do
        # shellcheck disable=SC2046,SC2086
        if notes=$(k get clusterobjectsyncs.reliablesyncs.kubeedge.io $(printf "$name.%s " $uids) --ignore-not-found -o name 2>"$tmp/err"); then
            [ -z "$notes" ] || since=$(now)
        else
            case $(kubectl_error) in *"doesn't have a resource type"* | *'(NotFound)'*) ;; *) return 1 ;; esac
        fi
        [ $(($(now) - since)) -le "$forgotten_for" ] || return 0
        nap 0.5
    done
    echo "KubeEdge's cloudcore has not removed the ClusterObjectSync of the old Node yet" >"$tmp/err"
    return 1
}

busy_pod() {
    # shellcheck disable=SC2016
    k get pods -A --chunk-size=0 --field-selector "spec.nodeName=$name" -o go-template='{{range .items}}{{if and (ne .status.phase "Succeeded") (ne .status.phase "Failed") -}}
{{$stays := false}}{{range .metadata.ownerReferences}}{{if eq .kind "DaemonSet"}}{{$stays = true}}{{end}}{{end -}}
{{$a := or .metadata.annotations .metadata}}{{if index $a "kubernetes.io/config.mirror"}}{{$stays = true}}{{end -}}
{{if not $stays}}{{.metadata.namespace}}/{{.metadata.name}}{{"\n"}}{{end}}{{end}}{{end}}' 2>"$tmp/err"
}

begin_renewal() {
    look
    is_kubeedge || refuse "KubeEdge does not run $name"
    if [ -z "$(v cidr)" ]; then say 0 "done" "the Node has no podCIDR already"; fi
    [ -z "$(v finalizers)" ] || refuse "the Node cannot be made anew while it has finalizers"
    [ "$(all cidrs | wc -l)" -le 1 ] || refuse "the Node has more than one podCIDR"
    [ "$(v ready)" = True ] || say 5 unreachable "the node is not Ready: KubeEdge must take part" # cloudcore may be away
    pods=$(busy_pod) || say 1 unknown "cannot list the pods of the node: $(kubectl_error)"
    [ -z "$pods" ] || refuse "the node is not drained: $(printf '%s\n' "$pods" | sed -n 1p)"
    old_uid=$(v uid)
    uids=$old_uid
    changed=yes
    write_copy create || say 1 unknown "cannot write ConfigMap $copy: $(kubectl_error)"
}

renew() {
    if read_copy; then
        [ "$(copied name)" = "$name" ] || refuse "ConfigMap $copy is not of a renewal of $name"
        log "goes on with ConfigMap $copy"
        changed=yes
    else
        case $(kubectl_error) in *'(NotFound)'*) ;; *) say 1 unknown "cannot read ConfigMap $copy: $(kubectl_error)" ;; esac
        begin_renewal
    fi
    end=$(($(now) + timeout))
    while :; do
        # Without "||", which would have the steps go on after an error.
        renew_step && step=0 || step=$?
        [ "$step" != 9 ] || break
        why=$(kubectl_error)
        [ "$(now)" -lt "$end" ] || unfinished "not done after ${timeout}s: $why"
        [ -z "$why" ] || log "$why"
        nap 0.5
    done
    k -n "${copy%/*}" delete configmap "${copy#*/}" --ignore-not-found >/dev/null 2>"$tmp/err" || unfinished "cannot delete the ConfigMap: $(kubectl_error)"
    say 0 "done" ""
}

# renew_step does the next step, and returns 9 when the new Node is there. It runs without set -e.
renew_step() {
    : >"$tmp/err"
    read_copy || return 1
    old_uid=$(copied uid)
    uids=$(copied uids)
    if read_node; then
        if [ "$(v uid)" = "$old_uid" ]; then
            if [ "$(copied version)" != "$(v rv)" ]; then # changed meanwhile
                { write_copy replace && read_copy; } || return 1
            fi
            delete_node "$(copied version)" || return 1
            log "the old Node is deleted"
        elif [ -n "$(v noted)" ]; then
            return 9
        else # edgecore has made one in between
            case " $uids " in
            *" $(v uid) "*) ;;
            *)
                uids="$uids $(v uid)"
                k -n "${copy%/*}" patch configmap "${copy#*/}" --type=merge -p "{\"data\":{\"uids\":\"$uids\"}}" >/dev/null 2>"$tmp/err" || return 1
                ;;
            esac
            delete_node "$(v rv)" || return 1
        fi
    else
        is_gone || return 1
    fi
    forgotten || return 1
    copied node | k create --validate=ignore -f - >/dev/null 2>"$tmp/err" || return 1
    log "the new Node is there"
    return 9
}

# --- options ---

command=${1:-}
[ $# = 0 ] || shift
labels='' taints=node-role.kubernetes.io/edge:NoSchedule copy='' timeout=600
exec 3>&1 >&2 # a trap runs with the redirections of what it interrupts
trap at_exit EXIT
trap stop HUP INT TERM
case $command in renew | 2k8s-edge | kubeedge) ;; *) usage ;; esac
while [ $# -gt 0 ]; do
    [ $# -ge 2 ] || usage "$1 needs a value"
    case $command$1 in
    *--node) name=$2 ;;
    renew--copy) copy=$2 ;;
    renew--timeout)
        case $2 in *[!0-9smh]* | '' | [smh]* | *[smh]?* | 0[0-9]*) usage "--timeout: $2 is not a time such as 90s, 10m or 1h" ;; esac
        case $2 in *m) timeout=$((${2%m} * 60)) ;; *h) timeout=$((${2%h} * 3600)) ;; *) timeout=${2%s} ;; esac
        ;;
    2k8s-edge--labels) labels=$2 ;;
    2k8s-edge--taints) taints=$2 ;;
    *) usage "unknown option $1" ;;
    esac
    shift 2
done
case $name in '' | *[!a-z0-9.-]* | -*) usage "--node must be the name of a Node" ;; esac
key='[A-Za-z0-9]([A-Za-z0-9._/-]*[A-Za-z0-9])?' value='([A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?)?'
each() { printf '%s\n' "$1" | tr ',' '\n' | sed '/^$/d'; }
bad=$(each "$labels" | grep -Evx -m 1 "$key=$value") && usage "--labels: '$bad' is not <key>=<value>"
bad=$(each "$taints" | grep -Evx -m 1 "$key(=$value)?:(NoSchedule|PreferNoSchedule|NoExecute)") && usage "--taints: '$bad' is not <key>[=<value>]:<effect>"
tmp=$(mktemp -d)

case $command in
renew)
    case $copy in *[!a-z0-9./-]* | */*/* | /* | */ | "${copy%/*}") usage "--copy must be <namespace>/<name>" ;; esac
    renew
    ;;
2k8s-edge)
    look
    is_kubeedge || [ -n "$(v seal)$(v agent)" ] || was_kubeedge || refuse "KubeEdge does not run $name, and the Node has not the roles edge and agent of its nodes"
    if [ "$(v agent)" = 2k8s-edge ] && [ -z "$(seal)" ]; then refuse "$name was not converted: it joined as a 2k8s-edge node"; fi
    change become_2k8s_edge
    ;;
kubeedge)
    look
    if [ -n "$(v agent)" ] && [ -z "$(seal)" ]; then refuse "$name was not converted: it joined as a 2k8s-edge node"; fi
    [ -z "$(v seal)$(v noted)" ] || change become_kubeedge
    read_node || say 1 unknown "cannot read the Node: $err"
    # shellcheck disable=SC2016
    stale=$(all condition | sed -n 's/^"\(Edge[A-Za-z]*\)"$/{"$patch":"delete","type":"\1"}/p' | joined)
    if [ -n "$stale" ]; then # without the label of a 2k8s-edge node nobody writes them
        k patch node "$name" --subresource=status --type=strategic -p "{\"status\":{\"conditions\":[$stale]}}" >/dev/null 2>"$tmp/err" ||
            say 1 unknown "cannot take off the conditions of a 2k8s-edge node: $(kubectl_error)"
    fi
    ;;
esac
say 0 "done" ""
