// Package controllertest holds what the tests of the 2k8s-hub controllers share.
package controllertest

import (
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

// Scheme returns a scheme with the core and the 2k8s-edge types.
func Scheme() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(edgev1.AddToScheme(s))
	return s
}

// Down is a nodes.Tunnels with the nodes whose tunnel is down.
type Down map[string]bool

// HasTunnel implements nodes.Tunnels.
func (d Down) HasTunnel(node string) bool { return !d[node] }
