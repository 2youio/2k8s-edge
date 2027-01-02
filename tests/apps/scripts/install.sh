#!/bin/sh
# install.sh install|uninstall: one step of an app's file, which the runner gives in STEP_*. It runs in the tools image.
set -eu
what=$1
if [ -n "${STEP_CHART:-}" ] && [ "$what" = uninstall ]; then
    helm uninstall "$STEP_RELEASE" -n "$NS" --ignore-not-found --wait --timeout 3m
    exit
fi

# What comes from elsewhere is kept, by its SHA-256.
file=/cache/downloads/${STEP_SHA256:-}
if [ -z "${STEP_SHA256:-}" ]; then
    file=$STEP_MANIFEST
elif [ ! -f "$file" ]; then
    mkdir -p /cache/downloads
    got=$(mktemp -d /cache/downloads/new.XXXXXX)
    trap 'rm -rf "$got"' EXIT
    if [ -n "${STEP_CHART:-}" ]; then
        n=0
        until helm pull "$STEP_CHART" ${STEP_REPO:+--repo "$STEP_REPO"} --version "$STEP_VERSION" -d "$got"; do
            n=$((n + 1))
            [ $n -lt 5 ] || exit 1
            sleep 5
        done
    else
        curl -fsSL --proto '=https' --retry 5 --max-time 300 -o "$got/manifest" "$STEP_MANIFEST"
    fi
    sum=$(cat "$got"/* | sha256sum)
    [ "${sum%% *}" = "$STEP_SHA256" ] || {
        echo "${STEP_CHART:-}${STEP_MANIFEST:-}: its SHA-256 is ${sum%% *}, not the one in the app's file" >&2
        exit 1
    }
    mv "$got"/* "$file"
fi

if [ -n "${STEP_CHART:-}" ]; then
    helm upgrade --install "$STEP_RELEASE" "$file" -n "$NS" ${STEP_VALUES:+-f "$STEP_VALUES"}
    exit
fi
# Not with -n, which refuses a manifest with objects of other namespaces: the kubeconfig has the app's.
if [ "$what" = uninstall ]; then
    kubectl delete --ignore-not-found --wait=false -f "$file"
else
    # Server-side: large CRDs do not fit into the annotation of a plain apply. Again, as CRDs take a moment to be served.
    kubectl apply --server-side --force-conflicts -f "$file" || {
        sleep 10
        kubectl apply --server-side --force-conflicts -f "$file"
    }
fi
