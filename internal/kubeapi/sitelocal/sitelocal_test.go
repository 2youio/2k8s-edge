package sitelocal

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
)

const (
	siteLocalSetting = "edge.2you.io/site-local"
	optOutLabel      = "service.2you.io/site-local"
)

func node(site string, annotations map[string]string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a1", Annotations: annotations}}
	if site != "" {
		n.Labels = map[string]string{"topology.2you.io/site": site}
	}
	return n
}

// endpoint is one named as its address.
func endpoint(name, node, zone string) discoveryv1.Endpoint {
	e := discoveryv1.Endpoint{Addresses: []string{name}}
	if node != "" {
		e.NodeName = &node
	}
	if zone != "" {
		e.Zone = &zone
	}
	return e
}

func slice(labels map[string]string) *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{Name: "s", Labels: labels},
		Endpoints: []discoveryv1.Endpoint{
			endpoint("own", "a1", "a"), endpoint("own-other-zone", "a1", "b"), endpoint("own-no-zone", "a1", ""),
			endpoint("site-a", "a2", "a"), endpoint("site-b", "b1", "b"), endpoint("core", "core", ""),
			endpoint("nowhere", "", ""), endpoint("empty", "x", "x"),
		},
	}
}

func endpointsObject(labels map[string]string) *corev1.Endpoints {
	at := func(name, node string) corev1.EndpointAddress {
		a := corev1.EndpointAddress{IP: name}
		if node != "" {
			a.NodeName = &node
		}
		return a
	}
	return &corev1.Endpoints{
		ObjectMeta: metav1.ObjectMeta{Name: "s", Labels: labels},
		Subsets: []corev1.EndpointSubset{
			{Addresses: []corev1.EndpointAddress{at("own", "a1"), at("site-a", "a2")}, NotReadyAddresses: []corev1.EndpointAddress{at("nowhere", "")}},
			{Addresses: []corev1.EndpointAddress{at("site-b", "b1")}, NotReadyAddresses: []corev1.EndpointAddress{at("own-not-ready", "a1")}},
			{Addresses: []corev1.EndpointAddress{at("core", "core")}},
		},
	}
}

func names(obj runtime.Object) []string {
	var out []string
	switch o := obj.(type) {
	case *discoveryv1.EndpointSlice:
		for _, e := range o.Endpoints {
			out = append(out, e.Addresses...)
		}
	case *corev1.Endpoints:
		for _, s := range o.Subsets {
			for _, a := range slices.Concat(s.Addresses, s.NotReadyAddresses) {
				out = append(out, a.IP)
			}
		}
	}
	return out
}

func TestApply(t *testing.T) {
	own := []string{"own", "own-other-zone", "own-no-zone", "nowhere"} // that one is on no node and in no zone
	ownAddresses := []string{"own", "nowhere", "own-not-ready"}
	all, allAddresses := names(slice(nil)), names(endpointsObject(nil))
	optOut := map[string]string{optOutLabel: "false"}
	for _, c := range []struct {
		name              string
		view              View
		labels            map[string]string
		slices, addresses []string
	}{
		{"site", Of(node("a", nil)), nil, []string{"own", "own-other-zone", "own-no-zone", "site-a", "nowhere"}, ownAddresses},
		{"no site", Of(node("", nil)), nil, all, allAddresses},
		{"nothing known", View{}, nil, []string{"nowhere"}, []string{"nowhere"}},
		{"no site, turned on", Of(node("", map[string]string{siteLocalSetting: "true"})), nil, own, ownAddresses},
		{"turned off", Of(node("a", map[string]string{siteLocalSetting: "false"})), nil, all, allAddresses},
		{"opt-out", Of(node("a", nil)), optOut, all, allAddresses},
		{"opt-out, nothing known", View{}, optOut, all, allAddresses},
		{"no opt-out", Of(node("", map[string]string{siteLocalSetting: "true"})), map[string]string{optOutLabel: "true"}, own, ownAddresses},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, in := range []struct {
				obj  runtime.Object
				want []string
			}{{slice(c.labels), c.slices}, {endpointsObject(c.labels), c.addresses}} {
				before := in.obj.DeepCopyObject()
				if got := names(c.view.Apply(in.obj)); !slices.Equal(got, in.want) {
					t.Errorf("%T: %q, want %q", in.obj, got, in.want)
				}
				if !equality.Semantic.DeepEqual(before, in.obj) {
					t.Errorf("%T: changed the shared object", in.obj)
				}
			}
		})
	}
}

func TestEmptiedObjects(t *testing.T) {
	v := View{}
	in := slice(nil)
	in.Endpoints = in.Endpoints[:1]
	if s := v.Apply(in).(*discoveryv1.EndpointSlice); s.Endpoints == nil || len(s.Endpoints) > 0 {
		t.Errorf("endpoints, which would be null in JSON if nil: %v", s.Endpoints)
	}
	e := endpointsObject(nil)
	e.Subsets = e.Subsets[1:]
	if e = v.Apply(e).(*corev1.Endpoints); e.Subsets != nil {
		t.Errorf("subsets without an address: %v", e.Subsets)
	}
}

// Some clients write "" for what they leave out.
func TestEmptyStringsArePlaceless(t *testing.T) {
	s := &discoveryv1.EndpointSlice{Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"x"}, NodeName: ptr.To(""), Zone: ptr.To("")}}}
	if got := names(Of(node("a", nil)).Apply(s)); !slices.Equal(got, []string{"x"}) {
		t.Errorf("got %q", got)
	}
}

func TestHints(t *testing.T) {
	v := Of(node("a", nil))
	zones := []discoveryv1.ForZone{{Name: "b"}}
	forNodes := []discoveryv1.ForNode{{Name: "a1"}}
	s := &discoveryv1.EndpointSlice{Endpoints: []discoveryv1.Endpoint{endpoint("x", "a1", "a"), endpoint("y", "a1", "a"), endpoint("z", "a1", "a")}}
	s.Endpoints[0].Hints = &discoveryv1.EndpointHints{ForZones: zones}
	s.Endpoints[1].Hints = &discoveryv1.EndpointHints{ForZones: zones, ForNodes: forNodes}
	got := v.Apply(s).(*discoveryv1.EndpointSlice).Endpoints
	if got[0].Hints != nil || got[2].Hints != nil {
		t.Errorf("zone hints kept: %v %v", got[0].Hints, got[2].Hints)
	}
	if h := got[1].Hints; h == nil || h.ForZones != nil || !slices.Equal(h.ForNodes, forNodes) {
		t.Errorf("node hints: %v", h)
	}
	s.Labels = map[string]string{optOutLabel: "false"}
	if got := v.Apply(s); got != runtime.Object(s) {
		t.Errorf("an opted-out slice was changed: %v", got)
	}
}

func TestSame(t *testing.T) {
	v := View{}
	for _, obj := range []runtime.Object{slice(nil), endpointsObject(nil)} {
		change := func(fn func(metav1.Object)) runtime.Object {
			o := obj.DeepCopyObject()
			fn(o.(metav1.Object))
			return o
		}
		written := change(func(o metav1.Object) {
			o.SetResourceVersion("7")
			o.SetGeneration(3)
			o.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "m"}})
			o.SetAnnotations(map[string]string{corev1.EndpointsLastChangeTriggerTime: "now"})
		})
		if !v.Same(obj, written) || written.(metav1.Object).GetAnnotations() == nil {
			t.Errorf("%T: a write that shows nothing new is a change", obj)
		}
		for what, other := range map[string]runtime.Object{
			"label":      change(func(o metav1.Object) { o.SetLabels(map[string]string{"x": "y"}) }),
			"annotation": change(func(o metav1.Object) { o.SetAnnotations(map[string]string{"x": "y"}) }),
			"deletion":   change(func(o metav1.Object) { o.SetDeletionTimestamp(ptr.To(metav1.Now())) }),
			"kind":       &corev1.Pod{},
		} {
			if v.Same(obj, other) {
				t.Errorf("%T: %s is no change", obj, what)
			}
		}
	}
	notReady := slice(nil)
	notReady.Endpoints[0].Conditions.Ready = ptr.To(false)
	if v.Same(slice(nil), notReady) {
		t.Error("readiness is no change")
	}
	if v.Same(&corev1.Pod{}, &corev1.Pod{}) {
		t.Error("claims to know Pods")
	}
}

func TestOffIgnoresTheSite(t *testing.T) {
	off := map[string]string{siteLocalSetting: "false"}
	if Of(node("a", off)) != Of(node("b", off)) {
		t.Error("a move would send everything again")
	}
}

func TestCovers(t *testing.T) {
	v := View{}
	for gvr, want := range map[schema.GroupVersionResource]bool{
		{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"}: true,
		{Version: "v1", Resource: "endpoints"}:                                 true,
		{Version: "v1", Resource: "services"}:                                  false,
	} {
		if v.Covers(gvr) != want {
			t.Errorf("%v: want %v", gvr, want)
		}
	}
}
