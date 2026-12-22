// Package node has the files that a release puts on its nodes: join.sh at a join, and
// 2k8s-kube-api, which has them built in, after an upgrade.
package node

import "embed"

// Files are the systemd units and join.sh with what it reads.
//
//go:embed *.service join.sh kubelet-config.yaml
var Files embed.FS
