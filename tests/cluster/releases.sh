# shellcheck shell=sh disable=SC2154 # the variables are run.sh's
# Read by kubeedge.sh and upgrade.sh: serves binaries as a release, for there may be none yet.

releases=$name-releases
releases_url=https://$releases

# add_release <tag> <name>-<version> <file> puts a binary into a release, and prints its sum.
add_release() {
    mkdir -p "$work/releases/$1"
    cp "$3" "$work/releases/$1/$2-linux-$arch"
    chmod 644 "$work/releases/$1/$2-linux-$arch" # nginx reads it as another user
    (cd "$work/releases/$1" && sha256sum "$2-linux-$arch")
}

# serve_releases <container>... serves them to the edge, with a certificate that these hosts trust.
serve_releases() {
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj "/CN=$releases" \
        -addext "subjectAltName=DNS:$releases" -keyout "$work/releases.key" -out "$work/releases.crt" 2>/dev/null
    cat >"$work/releases.conf" <<END
server {
    listen 443 ssl;
    ssl_certificate /etc/nginx/releases.crt;
    ssl_certificate_key /etc/nginx/releases.key;
    root /releases;
}
END
    docker create --name "$releases" --network "$edge_net" "$nginx_image" >/dev/null
    docker cp -q "$work/releases" "$releases:/releases"
    docker cp -q "$work/releases.crt" "$releases:/etc/nginx/releases.crt"
    docker cp -q "$work/releases.key" "$releases:/etc/nginx/releases.key"
    docker cp -q "$work/releases.conf" "$releases:/etc/nginx/conf.d/default.conf"
    docker start "$releases" >/dev/null
    for host in "$@"; do
        docker cp -q "$work/releases.crt" "$host:/etc/ssl/certs/$releases.pem"
        wait_for 30 docker exec "$host" curl -sS -o /dev/null --cacert "/etc/ssl/certs/$releases.pem" "$releases_url/"
    done
}

node() { kubectl get node edge-1 -o "jsonpath={$1}"; }
uncordoned() { cordoned=$(node .spec.unschedulable) && [ -z "$cordoned" ]; }
# is_well: edge-1 is Ready and takes pods. The hub writes that an upgrade is complete before it uncordons.
is_well() {
    wait_for 180 kubectl wait --for=condition=Ready node/edge-1 --timeout=5s
    wait_for 60 uncordoned
}

end_of() { kubectl get edgenodeupgrade "$1" -o 'jsonpath={.status.conditions[?(@.type=="Complete")].reason}'; }
has_ended() {
    [ -z "$(kubectl get edgenodeupgrade "$1" -o 'jsonpath={.status.conditions[?(@.type=="Invalid")].reason}')" ] || return 0 # refused
    case $(end_of "$1") in Succeeded | NodesFailed | Stopped) ;;
    *)
        kubectl get edgenodeupgrade "$1" -o 'jsonpath={.status}' # what wait_for shows in the end
        return 1
        ;;
    esac
}

# completes <EdgeNodeUpgrade> <reason> waits until it is complete, for this reason.
completes() {
    wait_for 1320 has_ended "$1"
    got=$(end_of "$1")
    [ "$got" = "$2" ] || {
        kubectl get edgenodeupgrade "$1" -o yaml
        fail "$1 ended with $got, not $2"
    }
}
failure_of() { kubectl get edgenodeupgrade "$1" -o 'jsonpath={.status.failed[0].reason}'; }

collect_more() {
    save upgrades kubectl get edgenodeupgrades,jobs,nodes,configmaps -n 2k8s-edge -o yaml
    save host-steps kubectl get podtemplates,jobs,pods -n 2k8s-edge-host -o yaml
    save releases docker logs "$releases"
    save "$edge-convert" on_edge sh -c 'cd /var/lib/2k8s-edge-convert && ls -lR . && tail -n +1 log result'
    save "$edge-containerd" on_edge containerd config dump
    save "$edge-units" on_edge systemctl cat edgecore.service kubelet.service 2k8s-kube-api.service
}
