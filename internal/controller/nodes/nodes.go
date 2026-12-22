// Package nodes holds what the 2k8s-hub controllers and the node agent share about Nodes.
package nodes

import (
	"encoding/json"
	"net/netip"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

// Scheme returns a scheme with the core and the 2k8s-edge types.
func Scheme() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(edgev1.AddToScheme(s))
	return s
}

// Tunnels tells whether a node's tunnel is up on any hub: the hub's tunnel registry knows.
type Tunnels interface {
	HasTunnel(node string) bool
}

// EdgeSelector selects the 2k8s-edge nodes.
var EdgeSelector = client.MatchingLabels{edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge}

// IsEdge reports whether a node is a 2k8s-edge node.
func IsEdge(n *corev1.Node) bool {
	return n.Labels[edgev1.LabelEdgeAgent] == edgev1.EdgeAgent2k8sEdge
}

// VirtualIP returns the virtual address 2k8s-hub gave an edge node.
func VirtualIP(n *corev1.Node) (netip.Addr, bool) {
	ip, err := netip.ParseAddr(n.Labels[edgev1.LabelVirtualIP])
	return ip, err == nil && ip.Is4() && IsEdge(n)
}

// VirtualIPKeys are a node's keys in an index by VirtualIP.
func VirtualIPKeys(n *corev1.Node) []string {
	if ip, ok := VirtualIP(n); ok {
		return []string{ip.String()}
	}
	return nil
}

// Condition returns a node condition, or nil.
func Condition(n *corev1.Node, t corev1.NodeConditionType) *corev1.NodeCondition {
	for i := range n.Status.Conditions {
		if n.Status.Conditions[i].Type == t {
			return &n.Status.Conditions[i]
		}
	}
	return nil
}

// IsReady reports whether a node's Ready condition is True.
func IsReady(n *corev1.Node) bool {
	c := Condition(n, corev1.NodeReady)
	return c != nil && c.Status == corev1.ConditionTrue
}

// Reported returns the versions the node's agent reports running, if any.
func Reported(n *corev1.Node) (edgev1.Versions, bool) {
	return Decode[edgev1.Versions](n, edgev1.AnnotationVersion)
}

// Decode reads a JSON annotation; ok is false when it is missing or malformed.
func Decode[T any](n *corev1.Node, key string) (v T, ok bool) {
	s, found := n.Annotations[key]
	if !found || json.Unmarshal([]byte(s), &v) != nil {
		var zero T
		return zero, false
	}
	return v, true
}

// Older reports whether a was created before b; the name decides between equals.
func Older(a, b metav1.Object) bool {
	ta, tb := a.GetCreationTimestamp(), b.GetCreationTimestamp()
	if !ta.Equal(&tb) {
		return ta.Before(&tb)
	}
	return a.GetName() < b.GetName()
}

// Encode returns the JSON form of an annotation value.
func Encode(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only plain structs are encoded
	}
	return string(b)
}

// SetAnnotation sets or, for an empty value, removes an annotation.
func SetAnnotation(o client.Object, key, value string) {
	a := o.GetAnnotations()
	if value == "" {
		delete(a, key)
		return
	}
	if a == nil {
		a = map[string]string{}
	}
	a[key] = value
	o.SetAnnotations(a)
}
