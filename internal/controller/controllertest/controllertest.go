// Package controllertest holds what the tests of the 2k8s-hub controllers share.
package controllertest

// Down is a nodes.Tunnels with the nodes whose tunnel is down.
type Down map[string]bool

// HasTunnel implements nodes.Tunnels.
func (d Down) HasTunnel(node string) bool { return !d[node] }
