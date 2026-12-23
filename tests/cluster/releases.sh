# shellcheck shell=sh disable=SC2154 # the variables are run.sh's
# Read by containerd.sh, kubeedge.sh and upgrade.sh: serves binaries as a release, for there may be none yet.

releases=$name-releases
releases_url=https://$releases

fetch() { # <url> <sum> <file>
    curl -fsSL --proto '=https' --retry 5 -o "$3" "$1"
    echo "$2  $3" | sha256sum -c - >/dev/null
}

# add_release <tag> <name>-<version> <file> [.tar.gz] puts a file into a release, and prints its sum.
add_release() {
    mkdir -p "$work/releases/$1"
    file=$2-linux-$arch${4:-}
    cp "$3" "$work/releases/$1/$file"
    chmod 644 "$work/releases/$1/$file" # nginx reads it as another user
    (cd "$work/releases/$1" && sha256sum "$file")
}

# add_current adds what edge-1 has already, and sets kubelet_version.
add_current() {
    docker cp -q "$edge:/usr/bin/kubelet" "$work/kubelet"
    kubelet_version=$(on_edge /usr/bin/kubelet --version | sed 's/.* //')
    add_release "kubelet-$kubelet_version" "kubelet-$kubelet_version" "$work/kubelet"
    add_release "v$version" "2k8s-kube-api-$version" "dist/2k8s-kube-api-$version-linux-$arch"
}

# containerd_file <container>: what its containerd runs from.
# shellcheck disable=SC2016 # for the shell of the host
containerd_file() { docker exec "$1" sh -c 'readlink "/proc/$(systemctl show -p MainPID --value containerd)/exe"'; }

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

# cut_power <container> ends all of it at once, and starts it again. A kill alone ends init first, and the node
# agent may still note that systemd does not answer.
cut_power() {
    docker kill -s STOP "$1" >/dev/null
    docker exec "$1" sh -c 'kill -KILL -1'
    docker kill "$1" >/dev/null
    docker start "$1" >/dev/null
    sleep 10 # for cgroup.service
}

node() { kubectl get node edge-1 -o "jsonpath={$1}"; }
uncordoned() { cordoned=$(node .spec.unschedulable) && [ -z "$cordoned" ]; }
# is_well: edge-1 is Ready and takes pods.
is_well() {
    wait_for 180 kubectl wait --for=condition=Ready node/edge-1 --timeout=5s
    uncordoned || fail "edge-1 is cordoned"
}

# ends_with <exit code> <command>... runs one of the scripts for a node. What it says is in $said.
ends_with() {
    want=$1
    shift
    said=$("$@") && got=0 || got=$?
    echo "$said"
    [ "$got" = "$want" ] || fail "$1 $2 ended with $got, not $want"
}
# because <pattern>: why the last one of them ended so.
because() {
    # shellcheck disable=SC2254 # a pattern
    case $(printf '%s\n' "$said" | sed -n 's/^reason=//p') in $1) ;; *) fail "it ended so for another reason" ;; esac
}

collect_more() {
    save nodes kubectl get nodes,configmaps -n 2k8s-edge -o yaml
    save host-steps kubectl get podtemplates,jobs,pods -n 2k8s-edge-host -o yaml
    save releases docker logs "$releases"
    save "$edge-convert" on_edge sh -c 'cd /var/lib/2k8s-edge-convert && ls -lR . && tail -n +1 log result'
    save "$edge-containerd" on_edge containerd config dump
    save "$edge-units" on_edge systemctl cat edgecore.service kubelet.service 2k8s-kube-api.service
}
