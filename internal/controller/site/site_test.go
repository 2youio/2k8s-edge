package site

import (
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/controller/podcidr"
)

type tunnels map[string]bool

func (t tunnels) HasTunnel(n string) bool { return t[n] }

func newClient(objs ...client.Object) client.Client {
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = edgev1.AddToScheme(s)
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(&edgev1.Site{}).Build()
}

func node(name, site string, ready bool) *corev1.Node {
	st := corev1.ConditionFalse
	if ready {
		st = corev1.ConditionTrue
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{
			edgev1.LabelSite: site, edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge}},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: st}}}}
}

func siteObj(name string, spec edgev1.SiteSpec) *edgev1.Site {
	return &edgev1.Site{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}
}

func reconcileStatus(t *testing.T, r *StatusReconciler, name string) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func getSite(t *testing.T, c client.Client, name string) *edgev1.Site {
	t.Helper()
	var s edgev1.Site
	if err := c.Get(t.Context(), client.ObjectKey{Name: name}, &s); err != nil {
		t.Fatal(err)
	}
	return &s
}

func TestSiteStatus(t *testing.T) {
	a, b, c3 := node("a", "berlin", true), node("b", "berlin", true), node("c", "berlin", false)
	b.Spec.PodCIDR, a.Spec.PodCIDR = "10.65.0.0/26", "10.65.0.64/26"
	c := newClient(siteObj("berlin", edgev1.SiteSpec{PodCIDR: "10.65.0.0/24"}), a, b, c3, node("p", "paris", true))
	r := &StatusReconciler{Client: c, Tunnels: tunnels{"a": true, "p": true}, Reserved: podcidr.NoneReserved, Period: 30 * time.Second}
	res := reconcileStatus(t, r, "berlin")
	if res.RequeueAfter > time.Minute || res.RequeueAfter == 0 {
		t.Fatalf("status must be updated within a minute: %v", res)
	}
	st := getSite(t, c, "berlin").Status
	if st.Nodes != 3 || st.ReadyNodes != 2 || st.ConnectedTunnels != 1 {
		t.Fatalf("counts %+v", st)
	}
	if len(st.PodCIDRAllocations) != 2 || st.PodCIDRAllocations[0] != (edgev1.PodCIDRAllocation{Node: "a", PodCIDR: "10.65.0.64/26"}) {
		t.Fatalf("allocations %+v", st.PodCIDRAllocations)
	}
	if *st.PodCIDRsFree != 2 || !meta.IsStatusConditionFalse(st.Conditions, edgev1.SiteRangeFull) ||
		!meta.IsStatusConditionFalse(st.Conditions, edgev1.SiteRangeConflict) {
		t.Fatalf("range %+v", st)
	}
	// Tunnels come up without an event: the periodic pass sees them.
	r.Tunnels = tunnels{"a": true, "b": true}
	reconcileStatus(t, r, "berlin")
	if got := getSite(t, c, "berlin").Status.ConnectedTunnels; got != 2 {
		t.Fatalf("tunnels %d", got)
	}
}

func TestSiteRangeFull(t *testing.T) {
	a, b := node("a", "berlin", true), node("b", "berlin", true)
	a.Spec.PodCIDR, b.Spec.PodCIDR = "10.65.0.0/26", "10.65.0.64/26"
	c := newClient(siteObj("berlin", edgev1.SiteSpec{PodCIDR: "10.65.0.0/25"}), a, b, node("c", "berlin", true))
	reconcileStatus(t, &StatusReconciler{Client: c, Tunnels: tunnels{}, Reserved: podcidr.NoneReserved}, "berlin")
	cond := meta.FindStatusCondition(getSite(t, c, "berlin").Status.Conditions, edgev1.SiteRangeFull)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Message != "0 free /26 in 10.65.0.0/25" {
		t.Fatalf("condition %+v", cond)
	}
}

func TestSiteRangeConflict(t *testing.T) {
	c := newClient(siteObj("berlin", edgev1.SiteSpec{PodCIDR: "10.65.0.0/25"}))
	r := &StatusReconciler{Client: c, Tunnels: tunnels{}, Reserved: func(context.Context) ([]netip.Prefix, error) {
		return []netip.Prefix{netip.MustParsePrefix("10.65.0.0/16")}, nil
	}}
	reconcileStatus(t, r, "berlin")
	cond := meta.FindStatusCondition(getSite(t, c, "berlin").Status.Conditions, edgev1.SiteRangeConflict)
	if cond == nil || cond.Status != metav1.ConditionTrue || !strings.Contains(cond.Message, "10.65.0.0/16") {
		t.Fatalf("condition %+v", cond)
	}
}

func TestSiteCreatedForLabelInUse(t *testing.T) {
	c := newClient(node("a", "berlin", true), node("b", "Bad_Name", true))
	r := &StatusReconciler{Client: c, Tunnels: tunnels{}, Reserved: podcidr.NoneReserved}
	for _, name := range []string{"berlin", "Bad_Name", "unused"} {
		reconcileStatus(t, r, name)
	}
	var sites edgev1.SiteList
	if err := c.List(t.Context(), &sites); err != nil {
		t.Fatal(err)
	}
	if len(sites.Items) != 1 || sites.Items[0].Name != "berlin" {
		t.Fatalf("sites %+v", sites.Items)
	}
	reconcileStatus(t, r, "berlin")
	s := getSite(t, c, "berlin")
	if s.Status.Nodes != 1 || s.Status.PodCIDRsFree != nil || len(s.Status.Conditions) != 0 {
		t.Fatalf("status %+v", s.Status)
	}
}

func TestSettings(t *testing.T) {
	autonomy, local := int64(172800), true
	labelled := node("labelled", "berlin", true)
	labelled.Labels[edgev1.AnnotationAutonomySeconds] = "3600"
	kubeedge := node("kubeedge", "berlin", true)
	delete(kubeedge.Labels, edgev1.LabelEdgeAgent)
	c := newClient(siteObj("berlin", edgev1.SiteSpec{AutonomySeconds: &autonomy, SiteLocal: &local}),
		node("plain", "berlin", true), labelled, kubeedge)
	r := &SettingsReconciler{Client: c}
	get := func(name string) *corev1.Node {
		t.Helper()
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: name}}); err != nil {
			t.Fatal(err)
		}
		var n corev1.Node
		if err := c.Get(t.Context(), client.ObjectKey{Name: name}, &n); err != nil {
			t.Fatal(err)
		}
		return &n
	}
	if n := get("plain"); nodes.AutonomySeconds(n) != 172800 || n.Annotations[edgev1.AnnotationSiteLocal] != "true" {
		t.Fatalf("plain: %v", n.Annotations)
	}
	if n := get("labelled"); nodes.AutonomySeconds(n) != 3600 {
		t.Fatalf("the node's own label must win: %d", nodes.AutonomySeconds(n))
	}
	if n := get("kubeedge"); len(n.Annotations) != 0 {
		t.Fatalf("not a 2k8s-edge node: %v", n.Annotations)
	}

	// Values the Site drops, or a node that leaves the site, lose the annotations.
	s := getSite(t, c, "berlin")
	s.Spec.SiteLocal = nil
	if err := c.Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if n := get("plain"); n.Annotations[edgev1.AnnotationSiteLocal] != "" || nodes.AutonomySeconds(n) != 172800 {
		t.Fatalf("plain: %v", n.Annotations)
	}
	n := get("plain")
	delete(n.Labels, edgev1.LabelSite)
	if err := c.Update(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	if n := get("plain"); len(n.Annotations) != 0 {
		t.Fatalf("left the site: %v", n.Annotations)
	}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "gone"}}); err != nil {
		t.Fatal(err)
	}
}

func TestWatches(t *testing.T) {
	a := node("a", "berlin", true)
	if got := siteOf(t.Context(), a); len(got) != 1 || got[0].Name != "berlin" {
		t.Fatalf("siteOf %v", got)
	}
	if siteOf(t.Context(), node("a", "", true)) != nil {
		t.Fatal("a node in no site wakes a Site")
	}
	r := &SettingsReconciler{Client: newClient(a, node("p", "paris", true))}
	if got := r.nodesOf(t.Context(), siteObj("berlin", edgev1.SiteSpec{})); len(got) != 1 || got[0].Name != "a" {
		t.Fatalf("nodesOf %v", got)
	}
	for _, tc := range []struct {
		name             string
		change           func(*corev1.Node)
		status, settings bool
	}{
		{"nothing", func(*corev1.Node) {}, false, false},
		{"moved", func(n *corev1.Node) { n.Labels[edgev1.LabelSite] = "paris" }, true, true},
		{"not Ready", func(n *corev1.Node) { n.Status.Conditions[0].Status = corev1.ConditionUnknown }, true, false},
		{"podCIDR", func(n *corev1.Node) { n.Spec.PodCIDR = "10.0.0.0/26" }, true, false},
		{"copied value changed", func(n *corev1.Node) { nodes.SetAnnotation(n, edgev1.AnnotationSiteLocal, "x") }, false, true},
	} {
		n := a.DeepCopy()
		tc.change(n)
		e := event.UpdateEvent{ObjectOld: a, ObjectNew: n}
		if siteStatusChanged(e) != tc.status || settingsChanged(e) != tc.settings {
			t.Errorf("%s: status %v, settings %v", tc.name, siteStatusChanged(e), settingsChanged(e))
		}
	}
}

func TestSiteDeletedWithNoNodes(t *testing.T) {
	c := newClient()
	reconcileStatus(t, &StatusReconciler{Client: c, Tunnels: tunnels{}, Reserved: podcidr.NoneReserved}, "berlin")
	if err := c.Get(t.Context(), client.ObjectKey{Name: "berlin"}, &edgev1.Site{}); !apierrors.IsNotFound(err) {
		t.Fatalf("Site created for no node: %v", err)
	}
}
