package site

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/controllertest"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/controller/sitesettings"
)

func noneReserved(context.Context) ([]netip.Prefix, error) { return nil, nil }

func noSettings(context.Context) (sitesettings.Settings, error) { return sitesettings.Settings{}, nil }

// newStatus returns a StatusReconciler in a cluster without site-settings and without pools of others.
func newStatus(c client.Client, down controllertest.Down) *StatusReconciler {
	return &StatusReconciler{Client: c, Tunnels: down, Reserved: noneReserved, Settings: noSettings,
		Pools: &Pools{Client: c, Live: c, Clock: clock.RealClock{}}, Period: 30 * time.Second}
}

// ready returns a Site's condition Ready as "True: <reason>" or "False: <reason>: <message>".
func ready(s *edgev1.Site, condition string) string {
	c := meta.FindStatusCondition(s.Status.Conditions, condition)
	switch {
	case c == nil:
		return ""
	case c.Status == metav1.ConditionTrue:
		return "True: " + c.Reason
	}
	return fmt.Sprintf("%s: %s: %s", c.Status, c.Reason, c.Message)
}

func newClient(objs ...client.Object) client.Client {
	return fake.NewClientBuilder().WithScheme(nodes.Scheme()).WithObjects(objs...).WithStatusSubresource(&edgev1.Site{}).Build()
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
	r := newStatus(c, controllertest.Down{"b": true, "c": true})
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
	r.Tunnels = controllertest.Down{"c": true}
	reconcileStatus(t, r, "berlin")
	if got := getSite(t, c, "berlin").Status.ConnectedTunnels; got != 2 {
		t.Fatalf("tunnels %d", got)
	}
}

// The CRD requires the counts, which a merge patch of a new status leaves out when they are 0.
func TestSiteStatusHasItsZeros(t *testing.T) {
	var sent []byte
	c := interceptor.NewClient(newClient(siteObj("new", edgev1.SiteSpec{}), node("a", "new", false)).(client.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, o client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			sent, _ = p.Data(o)
			return c.SubResource(sub).Patch(ctx, o, p, opts...)
		}})
	reconcileStatus(t, newStatus(c, controllertest.Down{"a": true}), "new")
	for _, field := range []string{"readyNodes", "connectedTunnels"} {
		if !strings.Contains(string(sent), `"`+field+`":0`) {
			t.Errorf("no %s in %s", field, sent)
		}
	}
}

func TestSiteRangeFull(t *testing.T) {
	a, b := node("a", "berlin", true), node("b", "berlin", true)
	a.Spec.PodCIDR, b.Spec.PodCIDR = "10.65.0.0/26", "10.65.0.64/26"
	c := newClient(siteObj("berlin", edgev1.SiteSpec{PodCIDR: "10.65.0.0/25"}), a, b, node("c", "berlin", true))
	reconcileStatus(t, newStatus(c, controllertest.Down{}), "berlin")
	cond := meta.FindStatusCondition(getSite(t, c, "berlin").Status.Conditions, edgev1.SiteRangeFull)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Message != "0 free /26 in 10.65.0.0/25" {
		t.Fatalf("condition %+v", cond)
	}
	if got := ready(getSite(t, c, "berlin"), edgev1.SiteReady); got != "False: NoFreeBlock: 0 free /26 in 10.65.0.0/25" {
		t.Fatal(got)
	}
}

func TestSiteRangeConflict(t *testing.T) {
	c := newClient(siteObj("berlin", edgev1.SiteSpec{PodCIDR: "10.65.0.0/25"}))
	r := newStatus(c, controllertest.Down{})
	r.Reserved = func(context.Context) ([]netip.Prefix, error) {
		return []netip.Prefix{netip.MustParsePrefix("10.65.0.0/16")}, nil
	}
	reconcileStatus(t, r, "berlin")
	cond := meta.FindStatusCondition(getSite(t, c, "berlin").Status.Conditions, edgev1.SiteRangeConflict)
	if cond == nil || cond.Status != metav1.ConditionTrue || !strings.Contains(cond.Message, "10.65.0.0/16") {
		t.Fatalf("condition %+v", cond)
	}
	if got := ready(getSite(t, c, "berlin"), edgev1.SiteReady); !strings.HasPrefix(got, "False: Overlap: ") {
		t.Fatal(got)
	}
}

// What the status had about the range goes when podCIDRs are turned off.
func TestSiteWithoutPodCIDRs(t *testing.T) {
	a := node("a", "berlin", true)
	a.Spec.PodCIDR = "10.65.0.0/26"
	c := newClient(siteObj("berlin", edgev1.SiteSpec{PodCIDR: "10.65.0.0/24"}), a)
	r := newStatus(c, controllertest.Down{})
	reconcileStatus(t, r, "berlin")
	if st := getSite(t, c, "berlin").Status; len(st.Conditions) != 3 || st.PodCIDRsFree == nil {
		t.Fatalf("before: %+v", st)
	}
	r.NoPodCIDRs = true
	reconcileStatus(t, r, "berlin")
	if st := getSite(t, c, "berlin").Status; st.Nodes != 1 || len(st.Conditions) != 1 || !meta.IsStatusConditionTrue(st.Conditions, edgev1.SiteReady) || st.PodCIDRsFree != nil || len(st.PodCIDRAllocations) > 0 {
		t.Fatalf("after: %+v", st)
	}
}

// A label makes no Site: it may be a typo.
func TestNoSiteForALabel(t *testing.T) {
	c := newClient(node("a", "berlni", true))
	if res := reconcileStatus(t, newStatus(c, nil), "berlni"); !res.IsZero() {
		t.Fatalf("%+v", res)
	}
	var sites edgev1.SiteList
	if err := c.List(t.Context(), &sites); err != nil || len(sites.Items) > 0 {
		t.Fatalf("sites %+v, %v", sites.Items, err)
	}
}

func TestSiteWithoutARange(t *testing.T) {
	c := newClient(siteObj("berlin", edgev1.SiteSpec{}), node("a", "berlin", true))
	reconcileStatus(t, newStatus(c, nil), "berlin")
	s := getSite(t, c, "berlin")
	if got := ready(s, edgev1.SiteReady); got != "True: Ready" || s.Status.Nodes != 1 || s.Status.PodCIDRsFree != nil || len(s.Status.Conditions) != 1 {
		t.Fatalf("%s, %+v", got, s.Status)
	}
	if !slices.Equal(s.Finalizers, []string{edgev1.FinalizerSite}) {
		t.Fatalf("finalizers %v", s.Finalizers)
	}
}

func TestZone(t *testing.T) {
	const zone = corev1.LabelTopologyZone
	c := newClient(siteObj("a", edgev1.SiteSpec{}))
	r := &SettingsReconciler{Client: c}
	for _, tc := range []struct {
		name               string
		site, zone, ours   string // before
		wantZone, wantOurs string
	}{
		{"one label at the join", "a", "", "", "a", "a"},
		{"both labels at the join", "a", "a", "", "a", ""},
		{"zone of a cloud", "a", "us-east-1a", "", "a", "a"},
		{"as it should be", "a", "a", "a", "a", "a"},
		{"another site", "b", "a", "a", "b", "b"},
		{"site and zone changed by hand", "b", "b", "a", "b", "b"},
		{"left the site", "", "a", "a", "", ""},
		{"left the site, zone by hand", "", "a", "", "a", ""},
		{"left the site, another zone since", "", "us-east-1a", "a", "us-east-1a", ""},
		{"in no site", "", "us-east-1a", "", "us-east-1a", ""},
	} {
		n := node(strings.ReplaceAll(strings.ReplaceAll(tc.name, " ", "-"), ",", ""), tc.site, true)
		nodes.SetLabel(n, edgev1.LabelSite, tc.site)
		nodes.SetLabel(n, zone, tc.zone)
		nodes.SetAnnotation(n, edgev1.AnnotationZone, tc.ours)
		if err := c.Create(t.Context(), n); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(n)}); err != nil {
			t.Fatal(err)
		}
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(n), n); err != nil {
			t.Fatal(err)
		}
		if n.Labels[zone] != tc.wantZone || n.Annotations[edgev1.AnnotationZone] != tc.wantOurs {
			t.Errorf("%s: zone %q, annotation %q", tc.name, n.Labels[zone], n.Annotations[edgev1.AnnotationZone])
		}
	}
}

// While there are KubeEdge nodes, the controller of NodeGroups sets the zones.
func TestZoneWithKubeEdge(t *testing.T) {
	old := node("kubeedge", "a", true)
	old.Status.NodeInfo.KubeletVersion = "v1.33.0-kubeedge-v1.20.0"
	c := newClient(node("n", "a", true), old)
	r := &SettingsReconciler{Client: c, KubeEdge: true}
	zone := func() string {
		t.Helper()
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "n"}}); err != nil {
			t.Fatal(err)
		}
		var n corev1.Node
		if err := c.Get(t.Context(), client.ObjectKey{Name: "n"}, &n); err != nil {
			t.Fatal(err)
		}
		return n.Labels[corev1.LabelTopologyZone]
	}
	if got := zone(); got != "" {
		t.Fatalf("zone %q beside a KubeEdge node", got)
	}
	if err := c.Delete(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	if got := zone(); got != "a" {
		t.Fatalf("zone %q when they are gone", got)
	}
}

func TestSettings(t *testing.T) {
	labelled := node("labelled", "berlin", true)
	labelled.Labels[edgev1.AnnotationAutonomySeconds] = "3600"
	kubeedge := node("kubeedge", "berlin", true)
	delete(kubeedge.Labels, edgev1.LabelEdgeAgent)
	c := newClient(siteObj("berlin", edgev1.SiteSpec{AutonomySeconds: ptr.To[int64](172800), SiteLocal: ptr.To(true)}),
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
	if n := get("plain"); *nodes.AutonomySeconds(n) != 172800 || n.Annotations[edgev1.AnnotationSiteLocal] != "true" {
		t.Fatalf("plain: %v", n.Annotations)
	}
	if n := get("labelled"); *nodes.AutonomySeconds(n) != 3600 {
		t.Fatalf("the node's own label must win: %d", *nodes.AutonomySeconds(n))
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
	if n := get("plain"); n.Annotations[edgev1.AnnotationSiteLocal] != "" || *nodes.AutonomySeconds(n) != 172800 {
		t.Fatalf("plain: %v", n.Annotations)
	}
	n := get("plain")
	delete(n.Labels, edgev1.LabelSite)
	if err := c.Update(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	if n := get("plain"); len(n.Annotations) != 0 || n.Labels[corev1.LabelTopologyZone] != "" {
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
		{"zone", func(n *corev1.Node) { n.Labels[corev1.LabelTopologyZone] = "x" }, false, true},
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
