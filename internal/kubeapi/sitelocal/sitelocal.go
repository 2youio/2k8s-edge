// Package sitelocal shows the clients of an edge node in a site only that site's endpoints.
package sitelocal

import (
	"maps"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// View implements cache.View for EndpointSlices and Endpoints. The zero View knows no node, and
// shows only endpoints that are on none.
type View struct {
	// off shows all endpoints: site-local is turned off for the node. The objects stay covered,
	// so that their watches are told when it is turned on.
	off bool
	// node and site match no endpoint when empty.
	node, site string
}

// Of is the View of a node's clients. Unless the Node says, site-local is on for one in a site.
func Of(n *corev1.Node) View {
	site := n.Labels[edgev1.LabelSite]
	on, ok := nodes.SiteLocal(n)
	if !ok {
		on = site != ""
	}
	if !on {
		return View{off: true}
	}
	return View{node: n.Name, site: site}
}

var (
	endpointSlices = discoveryv1.SchemeGroupVersion.WithResource("endpointslices")
	endpoints      = corev1.SchemeGroupVersion.WithResource("endpoints")
)

// Covers implements cache.View. Kubernetes serves EndpointSlices in no other version since 1.25.
func (v View) Covers(gvr schema.GroupVersionResource) bool {
	return gvr == endpointSlices || gvr == endpoints
}

// Apply implements cache.View.
func (v View) Apply(obj runtime.Object) runtime.Object {
	if o, ok := obj.(metav1.Object); ok && v.all(o) {
		return obj
	}
	switch o := obj.(type) {
	case *discoveryv1.EndpointSlice:
		return v.slice(o)
	case *corev1.Endpoints:
		return v.endpoints(o)
	}
	return obj
}

// all reports whether o is shown whole. The endpoint controllers copy a Service's labels to its
// EndpointSlices and Endpoints, so its opt-out is there. Those of default/kubernetes, which the
// apiserver writes, have only their own, and no node or zone either: package podaccess replaces them.
func (v View) all(o metav1.Object) bool {
	return v.off || o.GetLabels()[edgev1.LabelServiceSiteLocal] == "false"
}

// placed reports whether an endpoint is on a node or in a zone. Kubernetes gives those of pods a node; one
// without either was written by hand, often for something outside the cluster, and is no other site's.
func placed(node, zone *string) bool { return ptr.Deref(node, "") != "" || ptr.Deref(zone, "") != "" }

// is reports whether got is want, which matches nothing when empty.
func is(want string, got *string) bool { return want != "" && got != nil && *got == want }

func (v View) slice(s *discoveryv1.EndpointSlice) *discoveryv1.EndpointSlice {
	out := *s
	out.Endpoints = []discoveryv1.Endpoint{} // not null in JSON
	for _, e := range s.Endpoints {
		if !placed(e.NodeName, e.Zone) || is(v.node, e.NodeName) || is(v.site, e.Zone) {
			e.Hints = siteHints(e.Hints)
			out.Endpoints = append(out.Endpoints, e)
		}
	}
	return &out
}

// siteHints drops the zone hints: they spread load over all zones' endpoints, and would keep
// some of the site's own from use. A node hint still says which of them is nearest.
func siteHints(h *discoveryv1.EndpointHints) *discoveryv1.EndpointHints {
	if h == nil || len(h.ForZones) == 0 {
		return h
	}
	if len(h.ForNodes) == 0 {
		return nil
	}
	return &discoveryv1.EndpointHints{ForNodes: h.ForNodes}
}

// endpoints keeps the node's own addresses and those on no node: an address has a node but no zone, and
// which site another node is in is not known here.
func (v View) endpoints(e *corev1.Endpoints) *corev1.Endpoints {
	out := *e
	out.Subsets = nil
	for _, s := range e.Subsets {
		s.Addresses, s.NotReadyAddresses = v.addresses(s.Addresses), v.addresses(s.NotReadyAddresses)
		if len(s.Addresses)+len(s.NotReadyAddresses) > 0 {
			out.Subsets = append(out.Subsets, s)
		}
	}
	return &out
}

func (v View) addresses(in []corev1.EndpointAddress) (out []corev1.EndpointAddress) {
	for _, a := range in {
		if !placed(a.NodeName, nil) || is(v.node, a.NodeName) {
			out = append(out, a)
		}
	}
	return out
}

// Same implements cache.View: a and b differ at most in what every write changes.
func (View) Same(a, b runtime.Object) bool {
	x := bare(a)
	return x != nil && equality.Semantic.DeepEqual(x, bare(b))
}

// bare is a copy of obj with only what lasts of its metadata, nil for one that is not covered.
func bare(obj runtime.Object) runtime.Object {
	switch o := obj.(type) {
	case *discoveryv1.EndpointSlice:
		out := *o
		out.ObjectMeta = lasting(o.ObjectMeta)
		return &out
	case *corev1.Endpoints:
		out := *o
		out.ObjectMeta = lasting(o.ObjectMeta)
		return &out
	}
	return nil
}

// lasting is m without what changes with any endpoint, shown or not.
func lasting(m metav1.ObjectMeta) metav1.ObjectMeta {
	m.ResourceVersion, m.Generation, m.ManagedFields = "", 0, nil
	if _, ok := m.Annotations[corev1.EndpointsLastChangeTriggerTime]; ok {
		m.Annotations = maps.Clone(m.Annotations)
		delete(m.Annotations, corev1.EndpointsLastChangeTriggerTime)
	}
	return m
}
