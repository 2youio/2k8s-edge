#!/bin/sh
# Makes this host a 2k8s-edge node, or takes it out again. See README.md.
#
#   join.sh [-f <file>] [KEY=value ...]
#   join.sh reset [--keep-pods]
# and for deploy/kubeedge/convert.sh:
#   join.sh verify [-f <file>] [KEY=value ...]     checks the values, and changes nothing
#   join.sh stop                                   stops all units of the node
#
# It can run again at any time: a node that has joined keeps the versions and the kubelet config
# that the node agent has installed since.
set -eu
set +x # the token must not get into a trace
umask 022

ROOT=${JOIN_TEST_ROOT:-}
src=$(cd -- "$(dirname -- "$0")" && pwd)
opt=$ROOT/opt/2k8s-edge
etc=$ROOT/etc/2k8s-kube-api
state=$ROOT/var/lib/2k8s-kube-api
kubelet_dir=$ROOT/var/lib/kubelet
units_dir=$ROOT/etc/systemd/system
units='kubelet.service 2k8s-kube-api.service 2k8s-kube-api-failed.service'
containerd_dropin=$units_dir/containerd.service.d/50-2k8s-edge.conf # the node agent's
token_file=$etc/bootstrap-token
bootstrap_kubeconfig=$etc/bootstrap-kubeconfig
client_cert=$kubelet_dir/pki/kubelet-client-current.pem

log() { echo "join: $*" >&2; }
die() {
    log "$*"
    exit 1
}

# set_value takes one KEY=value. A value goes into a systemd EnvironmentFile as it is.
set_value() {
    case $1 in *=*) ;; *) die "an argument is not KEY=value" ;; esac
    key=${1%%=*}
    value=${1#*=}
    case $key in
    NODE_NAME | HUB_URL | HUB_CA | CLUSTER_CA | CLIENT_CA | TOKEN_FILE | KUBELET | KUBE_API | KUBELET_CONFIG | OFFLINE_WRITES) ;;
    NODE_LABELS | NODE_TAINTS | RESOLV_CONF | POD_SIGNER | RELEASES_URL | HTTPS_PROXY | NO_PROXY) ;;
    *) die "unknown key '$key'" ;;
    esac
    case $value in *[!][A-Za-z0-9._:/,=@%+~-]*) die "$key has a character that is not allowed" ;; esac
    eval "$key=\$value"
}

read_values() {
    [ -r "$1" ] || die "cannot read $1"
    while IFS= read -r line || [ -n "$line" ]; do
        case $line in '' | '#'*) continue ;; esac
        set_value "$line"
    done <"$1"
}

# put writes stdin to a file with a mode, whole or not at all.
put() {
    (umask 077 && cat >"$1.new")
    chmod "$2" "$1.new"
    mv -f "$1.new" "$1"
}

# install_version installs a binary as bin/<name>-<version>, and links bin/<name> to it.
install_version() {
    case $2 in '' | *[!A-Za-z0-9._+-]*) die "$3 does not tell its version" ;; esac
    to=$opt/bin/$1-$2
    cmp -s "$3" "$to" || put "$to" 755 <"$3"
    link "$opt/bin/$1" "$1-$2"
}

# link makes a relative link. On a node that has joined, one that works is the node agent's.
link() {
    if [ -n "$joined" ] && [ -e "$1" ]; then
        return
    fi
    ln -sfn "$2" "$1.new"
    mv -fT "$1.new" "$1"
}

is_pem() { [ -r "$1" ] && grep -q '^-----BEGIN CERTIFICATE-----' "$1"; }

# wait_for runs a command every second until it succeeds or that many seconds are over.
wait_for() {
    left=$1
    shift
    until "$@"; do
        left=$((left - 1))
        [ "$left" -gt 0 ] || return 1
        sleep 1
    done
}

remove_token() { rm -f "${token_file:?}" "${bootstrap_kubeconfig:?}"; }

install_token() {
    token=
    if [ "$TOKEN_FILE" = - ]; then
        read -r token || : # there may be no newline
    else
        [ -r "$TOKEN_FILE" ] || die "cannot read $TOKEN_FILE"
        read -r token <"$TOKEN_FILE" || :
    fi
    printf '%s\n' "$token" | grep -Eqx '[a-z0-9]{6}\.[a-z0-9]{16}' || die "TOKEN_FILE holds no bootstrap token"
    printf '%s\n' "$token" | put "$token_file" 600
    put "$bootstrap_kubeconfig" 600 <<END
apiVersion: v1
kind: Config
clusters:
  - name: edge
    cluster:
      server: https://127.0.0.1:10550
      certificate-authority: /var/lib/2k8s-kube-api/pki/local-ca.crt
users:
  - name: bootstrap
    user:
      tokenFile: /etc/2k8s-kube-api/bootstrap-token
contexts:
  - name: edge
    context:
      cluster: edge
      user: bootstrap
current-context: edge
END
}

# check opens the tunnel once, or with --wait-for-node waits until the node has joined.
check() {
    set -- "$@" --hub-url="$HUB_URL" --hub-ca="$HUB_CA" --cert="$client_cert" --key="$client_cert"
    [ ! -e "$token_file" ] || set -- "$@" --bootstrap-token-file="$token_file"
    HTTPS_PROXY=$HTTPS_PROXY NO_PROXY=$NO_PROXY "$KUBE_API" check "$@"
}

# verify reads the values of a join, and checks them.
verify() {
    NODE_NAME='' HUB_URL='' HUB_CA='' CLUSTER_CA='' CLIENT_CA='' TOKEN_FILE='' KUBELET='' KUBE_API=''
    NODE_LABELS='' NODE_TAINTS='node-role.kubernetes.io/edge:NoSchedule'
    KUBELET_CONFIG=$src/kubelet-config.yaml RESOLV_CONF='' POD_SIGNER='' RELEASES_URL='' OFFLINE_WRITES='' HTTPS_PROXY='' NO_PROXY=''
    unset https_proxy no_proxy # the service will not have them
    while [ $# -gt 0 ]; do
        if [ "$1" = -f ]; then
            [ $# -ge 2 ] || die "-f needs a file"
            read_values "$2"
            shift
        else
            set_value "$1"
        fi
        shift
    done
    for key in NODE_NAME HUB_URL HUB_CA CLUSTER_CA KUBELET KUBE_API; do
        eval "[ -n \"\$$key\" ]" || die "$key is required"
    done
    # One label: the kubelet's serving certificate is for this name.
    printf '%s\n' "$NODE_NAME" | grep -Eqx '[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?' || die "NODE_NAME must be one lower-case DNS label"
    case $NODE_NAME in localhost | kubernetes) die "NODE_NAME: $NODE_NAME is another server's name" ;; esac
    case $HUB_URL in wss://?*) ;; *) die "HUB_URL must start with wss://" ;; esac
    case $RELEASES_URL in *@*) die "RELEASES_URL must have no user" ;; '' | https://?*) ;; *) die "RELEASES_URL must start with https://" ;; esac
    # What 2k8s-kube-api would not start with.
    [ -z "$RELEASES_URL" ] || echo "$RELEASES_URL" | grep -Eq '^https://([A-Za-z0-9._-]+|\[[0-9A-Fa-f:]+\])(:[0-9]+)?(/([^%]|%[0-9A-Fa-f]{2})*)?$' ||
        die "RELEASES_URL is not a URL"
    is_pem "$HUB_CA" || die "HUB_CA: no certificate in $HUB_CA"
    is_pem "$CLUSTER_CA" || die "CLUSTER_CA: no certificate in $CLUSTER_CA"
    CLIENT_CA=${CLIENT_CA:-$CLUSTER_CA}
    is_pem "$CLIENT_CA" || die "CLIENT_CA: no certificate in $CLIENT_CA"
    [ -r "$KUBELET_CONFIG" ] || die "cannot read $KUBELET_CONFIG"
    if [ -z "$RESOLV_CONF" ]; then
        # With systemd-resolved, /etc/resolv.conf names a stub that no pod can reach.
        RESOLV_CONF=/etc/resolv.conf
        if systemctl is-active --quiet systemd-resolved.service; then
            RESOLV_CONF=/run/systemd/resolve/resolv.conf
        fi
    fi
    kubelet_version=$("$KUBELET" --version) || die "$KUBELET does not run"
    kube_api_version=$("$KUBE_API" version) || die "$KUBE_API does not run"
    if [ -n "$OFFLINE_WRITES" ]; then
        [ -r "$OFFLINE_WRITES" ] || die "cannot read $OFFLINE_WRITES"
        "$KUBE_API" check-offline-writes "$OFFLINE_WRITES" || die "OFFLINE_WRITES: $OFFLINE_WRITES is not valid"
    fi
}

join() {
    verify "$@"
    joined=
    if [ -e "$client_cert" ]; then
        joined=yes
        grep -qsx "NODE_NAME=$NODE_NAME" "$opt/etc/node.env" || die "this host is another node already: reset it first"
    elif [ -z "$TOKEN_FILE" ]; then
        die "TOKEN_FILE is required: this host has not joined yet"
    fi

    mkdir -p "$opt/bin" "$opt/etc/kubelet-config-first" "$units_dir" "$kubelet_dir"
    mkdir -p "$etc" "$state"
    chmod 700 "$etc" "$state"
    [ -z "$TOKEN_FILE" ] || install_token
    # Before anything starts: with an expired token the kubelet would only try for ever.
    check || {
        remove_token
        die "this host cannot join"
    }

    # Later, a change that the node agent has not finished would put files back over those of this join. An
    # upgrade that is not finished ends too.
    if [ -n "$joined" ] && [ -x "$opt/bin/2k8s-kube-api" ]; then
        timeout -k 10 180 "$opt/bin/2k8s-kube-api" rollback || log "a change of the node agent was not ended"
    fi
    put "$etc/hub-ca.crt" 644 <"$HUB_CA"
    put "$etc/cluster-ca.crt" 644 <"$CLUSTER_CA"
    put "$etc/client-ca.crt" 644 <"$CLIENT_CA"
    install_version kubelet "${kubelet_version#Kubernetes }" "$KUBELET"
    install_version 2k8s-kube-api "$kube_api_version" "$KUBE_API"
    put "$opt/etc/kubelet-config-first/config.yaml" 644 <"$KUBELET_CONFIG"
    link "$opt/etc/kubelet-config" kubelet-config-first
    [ -z "$OFFLINE_WRITES" ] || put "$opt/etc/offline-writes.yaml" 644 <"$OFFLINE_WRITES"
    put "$opt/etc/node.env" 600 <<END
NODE_NAME=$NODE_NAME
NODE_LABELS=capability.2you.io/edge-agent=2k8s-edge${NODE_LABELS:+,$NODE_LABELS}
NODE_TAINTS=edge.2you.io/pod-cidr-pending:NoSchedule${NODE_TAINTS:+,$NODE_TAINTS}
RESOLV_CONF=$RESOLV_CONF
HUB_URL=$HUB_URL
POD_SIGNER=$POD_SIGNER
RELEASES_URL=$RELEASES_URL
HTTPS_PROXY=$HTTPS_PROXY
NO_PROXY=$NO_PROXY
END
    for unit in $units; do
        put "$units_dir/$unit" 644 <"$src/$unit"
    done

    systemctl daemon-reload
    systemctl enable --quiet kubelet.service 2k8s-kube-api.service
    systemctl reset-failed 2k8s-kube-api.service 2>/dev/null || :
    systemctl restart 2k8s-kube-api.service
    wait_for 60 [ -e "$state/pki/local-ca.crt" ] || die "2k8s-kube-api does not start: see journalctl -u 2k8s-kube-api"
    systemctl restart kubelet.service
    log "waiting for the kubelet to get its certificate and make its Node"
    check --wait-for-node --timeout="${JOIN_TIMEOUT:-300}s" ||
        die "the node does not come up: see journalctl -u kubelet -u 2k8s-kube-api"
    remove_token
    log "node $NODE_NAME has joined"
}

stop_units() {
    for unit in "$@"; do
        systemctl stop "$unit" 2>/dev/null || ! systemctl is-active --quiet "$unit" || die "cannot stop $unit"
    done
}

# stop_rest stops all but the kubelet, and then the kubelet once more: the node agent may have
# started it again.
stop_rest() { stop_units 2k8s-kube-api-rollback.timer 2k8s-kube-api-rollback.service 2k8s-kube-api-failed.service 2k8s-kube-api.service kubelet.service; }

# mounts_below lists the mounts below a directory, the last one first.
mounts_below() {
    # A blank is \040 there; printf %b wants \0040.
    awk -v dir="$1/" 'index($2, dir) == 1 { gsub(/\\/, "\\0", $2); print $2 }' "${JOIN_TEST_MOUNTS:-/proc/self/mounts}" |
        tac | while IFS= read -r dir; do printf '%b\n' "$dir"; done
}

# clear deletes a directory. If it is a mount point or a symlink it stays, empty.
clear() {
    real=$(readlink -f "$1") && [ -d "$real" ] || return 0
    # Another file system that is still mounted below it keeps its data.
    rm -rf --one-file-system "${real:?}" || [ -z "$(ls -A "$real")" ] || die "cannot empty $real"
    [ ! -L "$1" ] || mkdir -p "$real"
}

remove_pods() {
    if ! command -v crictl >/dev/null; then
        log "no crictl: the pods are left in containerd"
    elif ! crictl --runtime-endpoint unix:///run/containerd/containerd.sock rmp --all --force >/dev/null; then
        log "some pods are left in containerd"
    fi
}

# own_containerd gives the host its own containerd back, if the node agent has put another in its place.
own_containerd() {
    [ -e "$containerd_dropin" ] || return 0
    rm -f "${containerd_dropin:?}"
    rmdir "${containerd_dropin%/*}" 2>/dev/null || : # there may be others
    sync
    systemctl daemon-reload
    systemctl restart containerd.service || die "the host's own containerd does not start; nothing was deleted"
}

# reset with --keep-pods is for another kubelet that takes over the pods, such as KubeEdge's.
reset() {
    case "$*" in
    '') keep= ;;
    --keep-pods) keep=yes ;;
    *) die "reset takes nothing but --keep-pods" ;;
    esac
    for dir in "$kubelet_dir" "$state" "$etc" "$opt"; do
        [ ! -L "$dir" ] || [ -d "$dir" ] || die "$dir links to no directory: is its volume mounted?"
    done
    real=$(readlink -f "$kubelet_dir") || real=$kubelet_dir
    # Not every mount of the host, and no name that is written another way in the list of them.
    case $real in / | *[!A-Za-z0-9._/-]*) die "$kubelet_dir links to '$real', which this script does not reset" ;; esac
    stop_units kubelet.service
    # With 2k8s-kube-api still there: the CNI plugin may need the API.
    [ -n "$keep" ] || remove_pods
    stop_rest
    systemctl disable --quiet kubelet.service 2k8s-kube-api.service 2>/dev/null || :
    own_containerd # the other one is in $opt
    if [ -n "$keep" ]; then
        rm -f "${kubelet_dir:?}/kubeconfig" "${kubelet_dir:?}"/pki/kubelet-client-* "${kubelet_dir:?}"/pki/kubelet-server-*
    else
        mounts_below "$real" | while IFS= read -r dir; do
            umount "$dir" || die "cannot unmount $dir; nothing was deleted"
        done
        clear "$kubelet_dir"
        ip link delete dummy-edge-dns 2>/dev/null || : # with --keep-pods the DNS's pod still needs it
    fi
    ip link delete dummy-edge-api 2>/dev/null || : # where pods reach 2k8s-kube-api
    for dir in "$state" "$etc" "$opt"; do
        clear "$dir"
    done
    for unit in $units; do
        rm -f "${units_dir:?}/${unit:?}"
    done
    systemctl daemon-reload
    [ -n "$keep" ] || log "this host is reset; delete its Node in the cluster too"
}

[ -n "$ROOT" ] || [ "$(id -u)" = 0 ] || die "must run as root"
case ${1:-} in
reset)
    shift
    reset "$@"
    ;;
verify)
    shift
    verify "$@"
    ;;
stop)
    stop_units kubelet.service
    stop_rest
    ;;
*) join "$@" ;;
esac
