// Package nodes holds what the 2k8s-hub controllers share about Nodes.
package nodes

import (
	"encoding/json"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

// Tunnels tells whether a node's tunnel is up. Lane S1's tunnel registry implements it.
type Tunnels interface {
	HasTunnel(node string) bool
}

// Recorder is the part of record.EventRecorder the controllers use.
type Recorder interface {
	Eventf(object runtime.Object, eventtype, reason, messageFmt string, args ...interface{})
}

// EdgeSelector selects the 2k8s-edge nodes.
var EdgeSelector = client.MatchingLabels{edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge}

// IsEdge reports whether a node is a 2k8s-edge node.
func IsEdge(n *corev1.Node) bool {
	return n.Labels[edgev1.LabelEdgeAgent] == edgev1.EdgeAgent2k8sEdge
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
	var v edgev1.Versions
	s, ok := n.Annotations[edgev1.AnnotationVersion]
	if !ok || json.Unmarshal([]byte(s), &v) != nil {
		return edgev1.Versions{}, false
	}
	return v, true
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
