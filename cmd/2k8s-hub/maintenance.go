package main

import (
	"flag"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/upgrade"
)

// maintenanceFlag is for clusters whose DaemonSets tolerate a taint of another name already.
func maintenanceFlag(fs *flag.FlagSet) *string {
	key := edgev1.TaintMaintenance
	fs.Func("maintenance-taint", "key of the NoExecute taint that takes DaemonSets off a node before work that needs it; the annotation <key>-daemonsets lists them; do not change it while a node has it (default "+key+")", func(s string) error {
		key = s
		return upgrade.CheckMaintenanceTaint(s)
	})
	return &key
}
