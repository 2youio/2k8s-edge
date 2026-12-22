package nodes

import (
	"strconv"

	corev1 "k8s.io/api/core/v1"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

// DefaultAutonomySeconds is a node's autonomy when neither it nor its Site gives one.
const DefaultAutonomySeconds int64 = 86400

// AutonomySeconds returns how long the node's pods tolerate a lost tunnel: the node's
// label, else the Site value 2k8s-hub copied to its annotation, else the default.
func AutonomySeconds(n *corev1.Node) int64 {
	for _, s := range []string{n.Labels[edgev1.AnnotationAutonomySeconds], n.Annotations[edgev1.AnnotationAutonomySeconds]} {
		if v, err := strconv.ParseInt(s, 10, 64); err == nil && v >= 0 {
			return v
		}
	}
	return DefaultAutonomySeconds
}

// SiteLocal returns whether endpoints are filtered to the node's site: the node's label,
// else the Site value; ok is false when neither says.
func SiteLocal(n *corev1.Node) (on, ok bool) {
	for _, s := range []string{n.Labels[edgev1.AnnotationSiteLocal], n.Annotations[edgev1.AnnotationSiteLocal]} {
		if v, err := strconv.ParseBool(s); err == nil {
			return v, true
		}
	}
	return false, false
}
