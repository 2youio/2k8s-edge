#!/bin/sh
# The same as link.sh, for hosts of their own that are reached by ssh, past the core. tests/apps calls it.
#   HOSTS        a file with a line for each edge node: <node> <user@address> [<port>]
#   SSH_OPTIONS  more options of ssh, such as -i <key>, separated by spaces
#   CUT_MINUTES  the link comes back by itself after them, 240 if not set
# The user of each host needs sudo without a password, and the host nft, curl and systemd.
set -eu

usage() {
    echo "usage: HOSTS=<file> tests/cluster/link-ssh.sh cut|restore
       HOSTS=<file> tests/cluster/link-ssh.sh restart-services|restart-host <node>
       HOSTS=<file> tests/cluster/link-ssh.sh load <node> <docker save's file>
       HOSTS=<file> tests/cluster/link-ssh.sh crictl <node> <argument>..." >&2
    exit 2
}
[ -r "${HOSTS:-}" ] || usage

nodes() { awk 'NF > 1 && $1 !~ /^#/ { print $1 }' "$HOSTS"; }
[ -n "$(nodes)" ] || {
    echo "$HOSTS names no node" >&2
    exit 1
}

# on <node> <command>: runs a command line there as root. Its input goes with it.
on() {
    where=$(awk -v n="$1" '$1 == n { print $2, ($3 ? $3 : 22); exit }' "$HOSTS")
    [ -n "$where" ] || {
        echo "$1 is not in $HOSTS" >&2
        exit 1
    }
    # shellcheck disable=SC2086 # the options are several words
    ssh -o BatchMode=yes -o ConnectTimeout=10 -o ServerAliveInterval=10 -o LogLevel=ERROR ${SSH_OPTIONS:-} -p "${where#* }" "${where% *}" \
        "sudo -n sh -c $(quoted "$2")"
}

# quoted <word>...: the words as a shell reads them.
quoted() {
    for word; do
        printf "'%s' " "$(printf %s "$word" | sed "s/'/'\\\\''/g")"
    done
}

# What breaks the link is on the host, to hold over a restart, and has an end, for a runner that died.
# It drops the packets to the hub, and to a proxy on the way, and from them, as link.sh does.
# shellcheck disable=SC2016 # for the host's shell
cut='set -eu
dir=/etc/2k8s-edge-test-link unit=2k8s-edge-test-link
[ ! -e "$dir/until" ] || [ "$(cat "$dir/until")" -le "$(date +%s)" ] || { systemctl start $unit.service; exit 0; }
env=/opt/2k8s-edge/etc/node.env
# rules <url>: those for its host and port, of IPv4 and IPv6.
rules() {
    at=${1#*://} at=${at%%/*} at=${at##*@}
    case $1 in http://*) port=80 ;; *) port=443 ;; esac
    case $at in
    *]) host=$at ;;
    *:*) port=${at##*:} host=${at%:*} ;;
    *) host=$at ;;
    esac
    host=${host#[} host=${host%]}
    addresses=$(getent ahosts "$host" | awk "{ sub(/%.*/, \"\", \$1); print \$1 }" | sort -u)
    [ -n "$addresses" ] || { echo "no address of $host" >&2; exit 1; }
    for a in $addresses; do
        case $a in *:*) ip=ip6 ;; *) ip=ip ;; esac
        echo "add rule inet edge_test_link out $ip daddr $a tcp dport $port drop"
        echo "add rule inet edge_test_link in $ip saddr $a tcp sport $port drop"
    done
}
hub=$(sed -n "s/^HUB_URL=//p" $env)
[ -n "$hub" ] || { echo "no HUB_URL in $env" >&2; exit 1; }
proxy=$(sed -n "s/^HTTPS_PROXY=//p" $env)
drops=$(rules "$hub") || [ -n "$proxy" ] # behind a proxy the host may not know the name
[ -z "$proxy" ] || drops="$drops
$(rules "$proxy")"
for c in nft curl; do command -v $c >/dev/null || { echo "no $c on this host" >&2; exit 1; }; done
mkdir -p "$dir"
cat >"$dir/rules" <<END
table inet edge_test_link
delete table inet edge_test_link
table inet edge_test_link {
  chain out { type filter hook output priority -300; }
  chain in { type filter hook input priority -300; }
}
$drops
END
cat >"$dir/run" <<"END"
#!/bin/sh
# Breaks the link until its time is over.
dir=/etc/2k8s-edge-test-link
left=$(($(cat $dir/until) - $(date +%s)))
[ "$left" -le 0 ] || { nft -f $dir/rules && exec sleep "$left"; }
END
cat >/etc/systemd/system/$unit.service <<END
[Unit]
Description=No way to the hub of 2k8s-edge, for a test
Wants=network-pre.target
Before=network-pre.target 2k8s-kube-api.service
DefaultDependencies=no
After=local-fs.target
[Service]
ExecStart=/bin/sh $dir/run
ExecStopPost=-/usr/bin/env nft delete table inet edge_test_link
[Install]
WantedBy=multi-user.target
END
echo $(($(date +%s) + MINUTES * 60)) >"$dir/until"
systemctl daemon-reload
systemctl enable -q $unit.service
systemctl restart $unit.service
i=0
until nft list table inet edge_test_link >/dev/null 2>&1; do
    i=$((i + 1))
    [ $i -lt 20 ] || { echo "the link is not broken" >&2; exit 1; }
    sleep 0.5
done'
# The ping's interval and its timeout are 90 s.
# shellcheck disable=SC2016
noticed='i=0
until curl -sk -m 5 "https://127.0.0.1:10550/healthz?verbose" | grep -q "tunnel down"; do
    i=$((i + 1))
    [ $i -lt 60 ] || { echo "$(hostname) has not noticed that the link is cut" >&2; exit 1; }
    sleep 2
done'
# shellcheck disable=SC2016
restore='unit=2k8s-edge-test-link
[ -e /etc/systemd/system/$unit.service ] || exit 0
systemctl disable -q --now $unit.service
rm -rf /etc/$unit /etc/systemd/system/$unit.service
systemctl daemon-reload
! nft list table inet edge_test_link >/dev/null 2>&1'

# everywhere <command>: on all hosts at the same time.
everywhere() {
    pids=
    for node in $(nodes); do
        on "$node" "$1" </dev/null &
        pids="$pids $!"
    done
    failed=0
    for pid in $pids; do wait "$pid" || failed=1; done
    return $failed
}

boot() { on "$1" 'cat /proc/sys/kernel/random/boot_id' </dev/null 2>/dev/null; }

case ${1:-} in
cut)
    everywhere "MINUTES=${CUT_MINUTES:-240}; $cut"
    everywhere "$noticed"
    ;;
restore) everywhere "$restore" ;;
restart-services)
    [ $# -eq 2 ] || usage
    on "$2" 'systemctl restart 2k8s-kube-api.service kubelet.service' </dev/null
    ;;
restart-host)
    [ $# -eq 2 ] || usage
    before=$(boot "$2") || before=
    [ -n "$before" ] || {
        echo "$2 does not answer" >&2
        exit 1
    }
    on "$2" 'systemd-run -q --on-active=1 systemctl reboot' </dev/null
    i=0
    until now=$(boot "$2") && [ -n "$now" ] && [ "$now" != "$before" ]; do
        i=$((i + 1))
        [ $i -lt 120 ] || {
            echo "$2 has not come back" >&2
            exit 1
        }
        sleep 5
    done
    ;;
load)
    [ $# -eq 3 ] || usage
    on "$2" 'ctr -n k8s.io images import - >/dev/null' <"$3"
    ;;
crictl)
    [ $# -gt 2 ] || usage
    node=$2
    shift 2
    on "$node" "crictl --runtime-endpoint unix:///run/containerd/containerd.sock $(quoted "$@")"
    ;;
*) usage ;;
esac
