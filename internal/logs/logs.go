// Package logs sets up the logging of the binaries.
package logs

import (
	"log/slog"
	"os"

	"github.com/go-logr/logr"
	"k8s.io/klog/v2"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

// Setup sends all logs, the Kubernetes libraries' too, to stderr as JSON. Call it once, first:
// klog's logger must not change while in use.
func Setup() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(log)
	klog.SetSlogLogger(log)
	ctrllog.SetLogger(logr.FromSlogHandler(log.Handler()))
}
