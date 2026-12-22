#!/bin/sh
# Regenerates deepcopy, CRD YAML and the typed clientset of api/edge/v1alpha1.
set -eu
cd "$(dirname "$0")/.."
CONTROLLER_TOOLS=${CONTROLLER_TOOLS:-v0.23.0}
CODE_GENERATOR=${CODE_GENERATOR:-v0.38.0}
MOD=github.com/2youio/2k8s-edge

go run "sigs.k8s.io/controller-tools/cmd/controller-gen@$CONTROLLER_TOOLS" \
	object paths=./api/edge/... \
	crd:crdVersions=v1 output:crd:dir=./deploy/crds

rm -rf api/client
go run "k8s.io/code-generator/cmd/client-gen@$CODE_GENERATOR" \
	--clientset-name versioned \
	--input-base "$MOD/api" \
	--input edge/v1alpha1 \
	--output-dir api/client/clientset \
	--output-pkg "$MOD/api/client/clientset" \
	--go-header-file /dev/null \
	--plural-exceptions EdgeNodeUpgrade:edgenodeupgrades
