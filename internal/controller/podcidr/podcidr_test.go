package podcidr

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/controller/sitesettings"
)

var epoch = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

func pfx(s string) netip.Prefix { return netip.MustParsePrefix(s) }

func pfxs(list ...string) []netip.Prefix {
	var out []netip.Prefix
	for _, s := range list {
		out = append(out, pfx(s))
	}
	return out
}

func TestNextAndFree(t *testing.T) {
	for _, tc := range []struct {
		name string
		rng  string
		mask int
		used []netip.Prefix
		next string
		free int64
	}{
		{"empty range", "10.65.0.0/20", 26, nil, "10.65.0.0/26", 64},
		{"first used", "10.65.0.0/20", 26, pfxs("10.65.0.0/26"), "10.65.0.64/26", 63},
		{"gap reused", "10.65.0.0/24", 26, pfxs("10.65.0.0/26", "10.65.0.128/26"), "10.65.0.64/26", 2},
		{"smaller used block", "10.65.0.0/24", 26, pfxs("10.65.0.8/29", "10.65.0.16/29"), "10.65.0.64/26", 3},
		{"wider used block", "10.65.0.0/24", 26, pfxs("10.65.0.0/25"), "10.65.0.128/26", 2},
		{"used outside", "10.65.0.0/24", 26, pfxs("10.66.0.0/24"), "10.65.0.0/26", 4},
		{"full", "10.65.0.0/25", 26, pfxs("10.65.0.0/26", "10.65.0.64/26"), "", 0},
		{"covered by one", "10.65.0.0/25", 26, pfxs("10.0.0.0/8"), "", 0},
		{"last block of the address space", "255.255.255.0/24", 25, pfxs("255.255.255.0/25"), "255.255.255.128/25", 1},
		{"mask shorter than range", "10.65.0.0/24", 20, nil, "", 0},
	} {
		got, ok := Next(pfx(tc.rng), tc.mask, tc.used)
		if ok != (tc.next != "") || (ok && got.String() != tc.next) {
			t.Errorf("%s: next %v %v, want %q", tc.name, got, ok, tc.next)
		}
		if free := Free(pfx(tc.rng), tc.mask, tc.used); free != tc.free {
			t.Errorf("%s: free %d, want %d", tc.name, free, tc.free)
		}
	}
}

// Next finds what a look at each block in turn finds.
func TestNextIsTheFirstFree(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	rng := pfx("10.64.0.0/18")
	for i := range 2000 {
		mask := 18 + rnd.IntN(9)
		var used []netip.Prefix
		for range rnd.IntN(40) {
			addr := netip.AddrFrom4([4]byte{10, 64, byte(rnd.IntN(80)), byte(rnd.IntN(256))})
			p := netip.PrefixFrom(addr, 19+rnd.IntN(14))
			if rnd.IntN(2) == 0 {
				p = p.Masked()
			}
			used = append(used, p)
		}
		var want netip.Prefix
		blocked := taken(rng, mask, used)
		for a, end := bounds(rng); a < end && !want.IsValid(); a += 1 << (32 - mask) {
			if !blocked[a] {
				want = netip.PrefixFrom(fromUint(uint32(a)), mask)
			}
		}
		if got, ok := Next(rng, mask, used); got != want || ok != want.IsValid() {
			t.Fatalf("%d: /%d beside %v: %v, want %v", i, mask, used, got, want)
		}
	}
}

func edgeNode(name, site string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name),
		Labels: map[string]string{edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge}}}
	if site != "" {
		n.Labels[edgev1.LabelSite] = site
	}
	return n
}

// newSite returns a Site that is Ready.
func newSite(name, cidr string, age int) *edgev1.Site {
	s := &edgev1.Site{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(epoch.Add(time.Duration(age) * time.Hour))},
		Spec: edgev1.SiteSpec{PodCIDR: cidr}}
	setReady(s, edgev1.SiteReady, metav1.ConditionTrue, "Ready", "")
	return s
}

func setReady(s *edgev1.Site, condition string, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{Type: condition, Status: status, Reason: reason, Message: message})
}

type env struct {
	t   *testing.T
	c   client.Client
	a   *Allocator
	rec *events.FakeRecorder
}

func newEnv(t *testing.T, objs ...client.Object) *env {
	return newEnvFuncs(t, interceptor.Funcs{}, objs...)
}

func newEnvFuncs(t *testing.T, f interceptor.Funcs, objs ...client.Object) *env {
	c := fake.NewClientBuilder().WithScheme(nodes.Scheme()).WithObjects(objs...).WithInterceptorFuncs(f).Build()
	rec := events.NewFakeRecorder(100)
	none := func(context.Context) ([]netip.Prefix, error) { return nil, nil }
	return &env{t: t, c: c, rec: rec, a: &Allocator{Client: c, Recorder: rec, DefaultRange: pfx("10.64.0.0/16"),
		Reserved: none, Settings: func(context.Context) (sitesettings.Settings, error) { return sitesettings.Settings{}, nil }, Retry: time.Minute}}
}

func (e *env) allocate(name string) (string, ctrl.Result) {
	e.t.Helper()
	res, err := e.a.Reconcile(e.t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
	if err != nil {
		e.t.Fatal(err)
	}
	return e.node(name).Spec.PodCIDR, res
}

func (e *env) node(name string) *corev1.Node {
	e.t.Helper()
	var n corev1.Node
	if err := e.c.Get(e.t.Context(), client.ObjectKey{Name: name}, &n); err != nil {
		e.t.Fatal(err)
	}
	return &n
}

func TestNodeJoinsASite(t *testing.T) {
	other := edgeNode("other", "berlin")
	other.Spec.PodCIDR = "10.65.0.0/26"
	n := edgeNode("n1", "berlin")
	n.Spec.Taints = []corev1.Taint{{Key: edgev1.TaintPodCIDRPending, Effect: corev1.TaintEffectNoSchedule}, {Key: "keep"}}
	e := newEnv(t, newSite("berlin", "10.65.0.0/20", 0), other, n)
	if got, _ := e.allocate("n1"); got != "10.65.0.64/26" {
		t.Fatalf("podCIDR %q", got)
	}
	got := e.node("n1")
	if len(got.Spec.PodCIDRs) != 1 || len(got.Spec.Taints) != 1 || got.Spec.Taints[0].Key != "keep" {
		t.Fatalf("spec %+v", got.Spec)
	}
	if again, _ := e.allocate("n1"); again != "10.65.0.64/26" {
		t.Fatal("allocated twice")
	}
}

func TestSiteMask(t *testing.T) {
	s := newSite("berlin", "10.65.0.0/20", 0)
	s.Spec.NodeCIDRMaskSize = ptr.To[int32](24)
	e := newEnv(t, s, edgeNode("n1", "berlin"))
	if got, _ := e.allocate("n1"); got != "10.65.0.0/24" {
		t.Fatalf("podCIDR %q", got)
	}
}

func TestRangeFull(t *testing.T) {
	a, b := edgeNode("a", "berlin"), edgeNode("b", "berlin")
	a.Spec.PodCIDR, b.Spec.PodCIDR = "10.65.0.0/26", "10.65.0.64/26"
	e := newEnv(t, newSite("berlin", "10.65.0.0/25", 0), a, b, edgeNode("n1", "berlin"))
	got, res := e.allocate("n1")
	if got != "" || res.RequeueAfter != time.Minute {
		t.Fatalf("podCIDR %q, %v", got, res)
	}
	if ev := <-e.rec.Events; !strings.Contains(ev, "no free /26 in the range of Site berlin") {
		t.Fatalf("event %q", ev)
	}
}

func TestDefaultRange(t *testing.T) {
	// The default range skips Sites' ranges and reserved ones.
	e := newEnv(t, newSite("berlin", "10.64.0.0/24", 0), newSite("bare", "", 0),
		edgeNode("n1", ""), edgeNode("n2", "bare"))
	e.a.Reserved = func(context.Context) ([]netip.Prefix, error) { return pfxs("10.64.1.0/24"), nil }
	if got, _ := e.allocate("n1"); got != "10.64.2.0/26" {
		t.Fatalf("node in no site: %q", got)
	}
	if got, _ := e.allocate("n2"); got != "10.64.2.64/26" {
		t.Fatalf("node of a Site without a range: %q", got)
	}
}

func TestNoDefaultRange(t *testing.T) {
	bare, sited := edgeNode("n1", ""), edgeNode("n3", "berlin")
	bare.Spec.Taints = []corev1.Taint{{Key: edgev1.TaintPodCIDRPending, Effect: corev1.TaintEffectNoSchedule}}
	e := newEnv(t, newSite("berlin", "10.65.0.0/20", 0), newSite("bare", "", 0), bare, edgeNode("n2", "bare"), sited)
	e.a.DefaultRange = netip.Prefix{}
	for _, name := range []string{"n1", "n2"} {
		if got, res := e.allocate(name); got != "" || res.RequeueAfter != time.Minute {
			t.Fatalf("%s: podCIDR %q, %v", name, got, res)
		}
		if ev := <-e.rec.Events; !strings.Contains(ev, "no --default-pod-cidr") {
			t.Fatalf("event %q", ev)
		}
	}
	if taints := e.node("n1").Spec.Taints; len(taints) != 1 {
		t.Fatalf("pods may start without a podCIDR: taints %v", taints)
	}
	if got, _ := e.allocate("n3"); got != "10.65.0.0/26" {
		t.Fatalf("node of a Site with a range: %q", got)
	}
}

func TestPodCIDROfAnotherAllocator(t *testing.T) {
	n := edgeNode("n1", "")
	n.CreationTimestamp = metav1.Now()
	n.Spec.Taints = []corev1.Taint{{Key: edgev1.TaintPodCIDRPending, Effect: corev1.TaintEffectNoSchedule}}
	e := newEnv(t, n)
	e.a.DefaultRange = netip.Prefix{}
	if _, res := e.allocate("n1"); res.RequeueAfter <= 0 || res.RequeueAfter > eventGrace || len(e.rec.Events) > 0 {
		t.Fatalf("a new node: %v, %d events", res, len(e.rec.Events))
	}
	n = e.node("n1")
	n.Spec.PodCIDR = "10.244.7.0/24" // by kube-controller-manager
	if err := e.c.Update(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.allocate("n1"); got != "10.244.7.0/24" || len(e.node("n1").Spec.Taints) > 0 {
		t.Fatalf("podCIDR %s, taints %v", got, e.node("n1").Spec.Taints)
	}
}

func TestNoPodCIDRs(t *testing.T) {
	pending := []corev1.Taint{{Key: edgev1.TaintPodCIDRPending, Effect: corev1.TaintEffectNoSchedule}, {Key: "keep"}}
	bare, sited, had, lost := edgeNode("bare", ""), edgeNode("sited", "berlin"), edgeNode("had", "berlin"), edgeNode("lost", "gone")
	for _, n := range []*corev1.Node{bare, sited, had, lost} {
		n.Spec.Taints = pending
	}
	had.Spec.PodCIDR = "10.65.0.0/26"
	e := newEnvFuncs(t, interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
		return errors.New("a list, for no podCIDR")
	}}, newSite("berlin", "10.65.0.0/20", 0), bare, sited, had, lost)
	e.a.NoPodCIDRs, e.a.DefaultRange = true, netip.Prefix{}
	e.a.Reserved = func(context.Context) ([]netip.Prefix, error) { return nil, errors.New("no pools") }
	if _, res := e.allocate("lost"); res.RequeueAfter == 0 || len(e.node("lost").Spec.Taints) != 2 {
		t.Error("a node without its Site does not wait")
	}
	if got := <-e.rec.Events; !strings.Contains(got, "SiteNotReady") {
		t.Errorf("event %q", got)
	}
	for name, want := range map[string]string{"bare": "", "sited": "", "had": "10.65.0.0/26"} {
		got, res := e.allocate(name)
		if taints := e.node(name).Spec.Taints; got != want || !res.IsZero() || len(taints) != 1 || taints[0].Key != "keep" {
			t.Errorf("%s: podCIDR %q, %v, taints %v", name, got, res, taints)
		}
		if e.a.wants(e.node(name)) {
			t.Errorf("%s: more to do", name)
		}
	}
	if len(e.rec.Events) > 0 {
		t.Errorf("event %q", <-e.rec.Events)
	}
}

func TestParseRange(t *testing.T) {
	if p, err := ParseRange("10.64.0.1/16"); err != nil || p != pfx("10.64.0.0/16") {
		t.Fatalf("%v %v", p, err)
	}
	for _, s := range []string{"", "10.64.0.0", "10.64.0.0/27", "fd00::/48"} {
		if _, err := ParseRange(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestNodeWaitsForItsSite(t *testing.T) {
	n := edgeNode("n1", "berlin")
	n.Spec.Taints = []corev1.Taint{{Key: edgev1.TaintPodCIDRPending, Effect: corev1.TaintEffectNoSchedule}}
	n.CreationTimestamp = metav1.Now()
	e := newEnv(t, n)
	e.a.NoPodCIDRs, e.a.DefaultRange = true, netip.Prefix{}
	pools := false
	e.a.Settings = func(context.Context) (sitesettings.Settings, error) { return sitesettings.Settings{Pools: pools}, nil }
	waits := func(want string) {
		t.Helper()
		_, res := e.allocate("n1")
		if res.RequeueAfter == 0 || res.RequeueAfter > time.Minute || !nodes.PodCIDRPending(e.node("n1")) {
			t.Fatalf("%v, %+v: must wait", res, e.node("n1").Spec.Taints)
		}
		select {
		case got := <-e.rec.Events:
			if want == "" || !strings.Contains(got, "SiteNotReady") || !strings.Contains(got, want) {
				t.Fatalf("event %q, want %q", got, want)
			}
		default:
			if want != "" {
				t.Fatalf("no event, want %q", want)
			}
		}
	}
	waits("") // young
	n = e.node("n1")
	n.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	if err := e.c.Update(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	waits("there is no Site berlin")
	s := &edgev1.Site{ObjectMeta: metav1.ObjectMeta{Name: "berlin", Finalizers: []string{edgev1.FinalizerSite}}}
	if err := e.c.Create(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	waits("not Ready yet")
	set := func(condition string, status metav1.ConditionStatus, reason, message string) {
		t.Helper()
		setReady(s, condition, status, reason, message)
		if err := e.c.Update(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	set(edgev1.SiteReady, metav1.ConditionFalse, edgev1.ReasonNoRange, "set podCIDR")
	waits("Site berlin is not Ready: set podCIDR")
	// Pools were turned on after the hub had last seen the Site.
	set(edgev1.SiteReady, metav1.ConditionTrue, "Ready", "")
	pools = true
	waits("not Ready yet")
	set(edgev1.SiteIPPoolReady, metav1.ConditionTrue, "Ready", "")
	if err := e.c.Delete(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	waits("is being deleted")
	if got := e.a.waiting(t.Context(), s); len(got) != 1 || got[0].Name != "n1" {
		t.Fatalf("the Site wakes %v", got)
	}

	if err := e.c.Get(t.Context(), client.ObjectKeyFromObject(s), s); err != nil {
		t.Fatal(err)
	}
	s.Finalizers = nil
	if err := e.c.Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	s = newSite("berlin", "", 0)
	setReady(s, edgev1.SiteIPPoolReady, metav1.ConditionTrue, "Ready", "")
	if err := e.c.Create(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if _, res := e.allocate("n1"); !res.IsZero() || nodes.PodCIDRPending(e.node("n1")) || e.node("n1").Labels[corev1.LabelTopologyZone] != "berlin" {
		t.Fatalf("%v, %+v: must begin, with its zone", res, e.node("n1"))
	}
	if got := e.a.waiting(t.Context(), s); len(got) != 0 {
		t.Fatalf("the Site wakes %v", got)
	}
}

// The last block of a range is this node's: a range without a free one is no reason to wait.
func TestNodeWithTheLastBlock(t *testing.T) {
	n := edgeNode("n1", "berlin")
	n.Spec.Taints = []corev1.Taint{{Key: edgev1.TaintPodCIDRPending, Effect: corev1.TaintEffectNoSchedule}}
	SetNodeCIDR(n, pfx("10.65.0.0/26"))
	s := newSite("berlin", "10.65.0.0/26", 0)
	setReady(s, edgev1.SiteReady, metav1.ConditionFalse, edgev1.ReasonNoFreeBlock, "0 free")
	e := newEnv(t, s, n)
	if e.allocate("n1"); nodes.PodCIDRPending(e.node("n1")) {
		t.Fatal("waits")
	}
}

// With pools a Site's range is for its pool.
func TestPodCIDRsBesidePools(t *testing.T) {
	s := newSite("berlin", "10.65.0.0/20", 0)
	s.Status.PodCIDR = "10.65.0.0/20"
	chosen := newSite("paris", "", 1)
	chosen.Status.PodCIDR = "10.64.0.0/20"
	for _, s := range []*edgev1.Site{s, chosen} {
		setReady(s, edgev1.SiteIPPoolReady, metav1.ConditionTrue, "Ready", "")
	}
	n1, n2 := edgeNode("n1", "berlin"), edgeNode("n2", "berlin")
	n1.Spec.Taints = []corev1.Taint{{Key: edgev1.TaintPodCIDRPending, Effect: corev1.TaintEffectNoSchedule}}
	n2.Spec.Taints = n1.Spec.Taints
	e := newEnv(t, s, chosen, n1, n2)
	e.a.Settings = func(context.Context) (sitesettings.Settings, error) { return sitesettings.Settings{Pools: true}, nil }
	if got, _ := e.allocate("n1"); got != "10.64.16.0/26" {
		t.Fatalf("podCIDR %q, want one of the default range that no Site has", got)
	}
	e.a.DefaultRange = netip.Prefix{}
	if got, res := e.allocate("n2"); got != "" || !res.IsZero() || nodes.PodCIDRPending(e.node("n2")) {
		t.Fatalf("podCIDR %q, %v: without a default range it needs none", got, res)
	}
}

// A Site that has a pool keeps it when pools are turned off, and gives no podCIDRs from its range.
func TestPodCIDRsOfASiteWithAPool(t *testing.T) {
	s := newSite("berlin", "10.65.0.0/20", 0)
	s.Status.PodCIDR, s.Status.IPPool = "10.65.0.0/20", "berlin"
	n1, n2 := edgeNode("n1", "berlin"), edgeNode("n2", "berlin")
	n1.Spec.Taints = []corev1.Taint{{Key: edgev1.TaintPodCIDRPending, Effect: corev1.TaintEffectNoSchedule}}
	n2.Spec.Taints = n1.Spec.Taints
	e := newEnv(t, s, n1, n2)
	e.a.Reserved = func(context.Context) ([]netip.Prefix, error) { return pfxs("10.65.0.0/20"), nil }
	if got, _ := e.allocate("n1"); got != "10.64.0.0/26" {
		t.Fatalf("podCIDR %q, want one of the default range", got)
	}
	e.a.DefaultRange = netip.Prefix{}
	if got, res := e.allocate("n2"); got != "" || !res.IsZero() || nodes.PodCIDRPending(e.node("n2")) {
		t.Fatalf("podCIDR %q, %v: without a default range it needs none", got, res)
	}
}

func TestOverlappingRanges(t *testing.T) {
	e := newEnv(t, newSite("berlin", "10.65.0.0/20", 0), newSite("paris", "10.65.8.0/24", 1),
		edgeNode("b", "berlin"), edgeNode("p", "paris"))
	if got, _ := e.allocate("p"); got != "" {
		t.Fatalf("newer overlapping Site gave %q", got)
	}
	if got, _ := e.allocate("b"); got != "10.65.0.0/26" {
		t.Fatalf("older Site gave %q", got)
	}
	e.a.Reserved = func(context.Context) ([]netip.Prefix, error) { return pfxs("10.65.0.0/16"), nil }
	n := edgeNode("b2", "berlin")
	if err := e.c.Create(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.allocate("b2"); got != "" {
		t.Fatalf("Site over a Calico pool gave %q", got)
	}
}

func TestOtherNodesLeftAlone(t *testing.T) {
	core := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "core"}}
	e := newEnv(t, core)
	if got, _ := e.allocate("core"); got != "" {
		t.Fatalf("core node given %q", got)
	}
	if _, err := e.a.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "gone"}}); err != nil {
		t.Fatal(err)
	}
}

// staleList hides podCIDRs from List, as a cache that lags behind the writes.
func staleList(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.List(ctx, list, opts...); err != nil {
		return err
	}
	if nl, ok := list.(*corev1.NodeList); ok {
		for i := range nl.Items {
			nl.Items[i].Spec.PodCIDR, nl.Items[i].Spec.PodCIDRs = "", nil
		}
	}
	return nil
}

func TestStaleCacheDoesNotGiveABlockTwice(t *testing.T) {
	e := newEnvFuncs(t, interceptor.Funcs{List: staleList}, newSite("berlin", "10.65.0.0/20", 0),
		edgeNode("n1", "berlin"), edgeNode("n2", "berlin"))
	a, _ := e.allocate("n1")
	b, _ := e.allocate("n2")
	if a != "10.65.0.0/26" || b != "10.65.0.64/26" {
		t.Fatalf("got %q and %q", a, b)
	}
}

func TestFailedWriteKeepsTheBlock(t *testing.T) {
	fail := true
	e := newEnvFuncs(t, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
		if fail {
			return errors.New("timeout")
		}
		return c.Patch(ctx, o, p, opts...)
	}}, newSite("berlin", "10.65.0.0/20", 0), edgeNode("n1", "berlin"), edgeNode("n2", "berlin"))
	if _, err := e.a.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "n1"}}); err == nil {
		t.Fatal("no error")
	}
	fail = false
	if got, _ := e.allocate("n2"); got != "10.65.0.64/26" {
		t.Fatalf("n2 given n1's block: %q", got)
	}
	if got, _ := e.allocate("n1"); got != "10.65.0.0/26" {
		t.Fatalf("n1 %q", got)
	}
}

func TestRecreatedNodeGetsAFreshBlock(t *testing.T) {
	e := newEnv(t, newSite("berlin", "10.65.0.0/20", 0), edgeNode("n1", "berlin"))
	e.allocate("n1")
	if err := e.c.Delete(t.Context(), e.node("n1")); err != nil {
		t.Fatal(err)
	}
	n := edgeNode("n1", "berlin")
	n.UID = "second"
	if err := e.c.Create(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.allocate("n1"); got != "10.65.0.0/26" {
		t.Fatalf("podCIDR %q", got)
	}
}

func pool(name, cidr string, disabled bool) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "crd.projectcalico.org/v1", "kind": "IPPool",
		"metadata": map[string]any{"name": name}, "spec": map[string]any{"cidr": cidr, "disabled": disabled}}}
}

func TestCalicoPools(t *testing.T) {
	s := nodes.Scheme()
	gv := schema.GroupVersion{Group: "crd.projectcalico.org", Version: "v1"}
	s.AddKnownTypeWithName(gv.WithKind("IPPool"), &unstructured.Unstructured{})
	s.AddKnownTypeWithName(gv.WithKind("IPPoolList"), &unstructured.UnstructuredList{})
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(pool("v4", "10.1.0.0/16", false),
		pool("v6", "fd00::/48", false), pool("routed", "10.65.0.0/20", true)).Build()
	clk := clocktesting.NewFakePassiveClock(epoch)
	pools := CalicoPools(c, clk)
	want := func(want ...string) {
		t.Helper()
		if got, err := pools(t.Context()); err != nil || !slices.Equal(got, pfxs(want...)) {
			t.Fatalf("got %v, %v; want %v", got, err, want)
		}
	}
	want("10.1.0.0/16")
	if err := c.Create(t.Context(), pool("new", "10.2.0.0/16", false)); err != nil {
		t.Fatal(err)
	}
	want("10.1.0.0/16") // kept for a minute
	clk.SetTime(epoch.Add(poolsTTL))
	want("10.2.0.0/16", "10.1.0.0/16")

	for _, tc := range []struct {
		err  error
		fail bool
	}{
		{&meta.NoKindMatchError{GroupKind: schema.GroupKind{Kind: "IPPool"}}, false}, // no Calico CRDs
		{errors.New("apiserver down"), true},
	} {
		c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return tc.err }}).Build()
		if _, err := CalicoPools(c, clk)(t.Context()); (err != nil) != tc.fail {
			t.Errorf("%v: error %v", tc.err, err)
		}
	}
}
