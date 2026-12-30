package site

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/controllertest"
	"github.com/2youio/2k8s-edge/internal/controller/sitesettings"
)

const settingsYAML = `
pools: calico
podCIDR: 10.64.0.0/10
reservedCIDRs: [10.64.0.0/20]
ipPool: {vxlanMode: Always, natOutgoing: true}
`

// cluster is one with Calico, whose Sites a hub sees to.
type cluster struct {
	t   *testing.T
	c   client.WithWatch
	r   *StatusReconciler
	clk *clocktesting.FakePassiveClock
	set string
	// writes counts the hub's writes; the one of the number dieAfter is made, and the hub ends.
	writes, dieAfter int
	// fail, if set, may refuse a request of the hub.
	fail func(verb, kind string) error
}

func newCluster(t *testing.T, objs ...client.Object) *cluster {
	k := &cluster{t: t, clk: clocktesting.NewFakePassiveClock(time.Now()), set: settingsYAML}
	k.c = newClient(objs...).(client.WithWatch)
	k.hub()
	return k
}

// hub starts a hub that knows nothing of the one before.
func (k *cluster) hub() {
	kind := func(o any) string {
		if u, ok := o.(interface {
			GetObjectKind() schema.ObjectKind
		}); ok && u.GetObjectKind().GroupVersionKind().Kind != "" {
			return strings.TrimSuffix(u.GetObjectKind().GroupVersionKind().Kind, "List")
		}
		return strings.TrimSuffix(strings.TrimPrefix(fmt.Sprintf("%T", o), "*v1alpha1."), "List")
	}
	ask := func(verb string, o any) error {
		if k.fail != nil {
			return k.fail(verb, kind(o))
		}
		return nil
	}
	write := func(verb string, o any, f func() error) error {
		if err := ask(verb, o); err != nil {
			return err
		}
		if err := f(); err != nil {
			return err
		}
		if k.writes++; k.writes == k.dieAfter {
			return errors.New("the hub ends")
		}
		return nil
	}
	c := interceptor.NewClient(k.c, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			if err := ask("list", l); err != nil {
				return err
			}
			return c.List(ctx, l, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			return write("create", o, func() error { return c.Create(ctx, o, opts...) })
		},
		Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
			return write("patch", o, func() error { return c.Patch(ctx, o, p, opts...) })
		},
		Delete: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.DeleteOption) error {
			return write("delete", o, func() error { return c.Delete(ctx, o, opts...) })
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, o client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			return write("patch", o, func() error { return c.SubResource(sub).Patch(ctx, o, p, opts...) })
		},
	})
	k.r = &StatusReconciler{Client: c, Tunnels: controllertest.Down{}, Reserved: noneReserved, Period: 30 * time.Second,
		Pools: &Pools{Client: c, Live: c, Clock: k.clk},
		Settings: func(context.Context) (sitesettings.Settings, error) {
			s, err := sitesettings.Parse(map[string]string{edgev1.SiteSettingsKey: k.set})
			if err != nil {
				return sitesettings.Settings{Pools: true, Invalid: err.Error()}, nil
			}
			return s, nil
		}}
}

// pass lets the time of a period go by, and has the hub see to some Sites.
func (k *cluster) pass(names ...string) ctrl.Result {
	k.t.Helper()
	k.clk.SetTime(k.clk.Now().Add(k.r.Period))
	var res ctrl.Result
	for _, name := range names {
		res = reconcileStatus(k.t, k.r, name)
	}
	return res
}

func (k *cluster) make(o client.Object) {
	k.t.Helper()
	if err := k.c.Create(k.t.Context(), o); err != nil {
		k.t.Fatal(err)
	}
}

func (k *cluster) pool(name string) *unstructured.Unstructured {
	k.t.Helper()
	u := ipPool(name, "", 0, "")
	if err := k.c.Get(k.t.Context(), client.ObjectKey{Name: name}, u); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		k.t.Fatal(err)
	}
	return u
}

func (k *cluster) edit(o client.Object, f func()) {
	k.t.Helper()
	if err := k.c.Get(k.t.Context(), client.ObjectKeyFromObject(o), o); err != nil {
		k.t.Fatal(err)
	}
	f()
	if err := k.c.Update(k.t.Context(), o); err != nil {
		k.t.Fatal(err)
	}
}

// expect checks a Site: its range and what Ready says, of which want is the start; with pools, IPPoolReady
// says the same.
func (k *cluster) expect(name, rng, want string) *edgev1.Site {
	k.t.Helper()
	s := getSite(k.t, k.c, name)
	if got := ready(s, edgev1.SiteReady); !strings.HasPrefix(got, want) || ready(s, edgev1.SiteIPPoolReady) != got && s.DeletionTimestamp == nil {
		k.t.Fatalf("%s: %s, IPPoolReady %s, want %s", name, got, ready(s, edgev1.SiteIPPoolReady), want)
	}
	if s.Status.PodCIDR != rng {
		k.t.Fatalf("%s: range %q, want %q", name, s.Status.PodCIDR, rng)
	}
	return s
}

func ipPool(name, cidr string, blockSize int64, selector string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetGroupVersionKind(calico.WithKind("IPPool"))
	u.SetName(name)
	if cidr != "" {
		u.Object["spec"] = map[string]any{"cidr": cidr, "blockSize": blockSize, "nodeSelector": selector,
			"vxlanMode": "Always", "ipipMode": "Never", "natOutgoing": true}
	}
	return u
}

// ipamBlock is a block with one address in use on each of the nodes.
func ipamBlock(cidr, owner string, users ...string) *unstructured.Unstructured {
	allocations, attributes := []any{nil}, []any{}
	for i, name := range users {
		allocations = append(allocations, int64(i), nil)
		attributes = append(attributes, map[string]any{"handle_id": "h", "secondary": map[string]any{"node": name}})
	}
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"cidr": cidr, "affinity": "host:" + owner,
		"allocations": allocations, "attributes": attributes, "deleted": false}}}
	u.SetGroupVersionKind(calico.WithKind("IPAMBlock"))
	u.SetName(strings.NewReplacer(".", "-", "/", "-").Replace(cidr))
	return u
}

func specOf(u *unstructured.Unstructured, field string) any {
	v, _, _ := unstructured.NestedFieldNoCopy(u.Object, "spec", field)
	return v
}

func TestPoolOfANewSite(t *testing.T) {
	k := newCluster(t, siteObj("berlin", edgev1.SiteSpec{PodCIDR: "10.65.0.0/20"}),
		siteObj("large", edgev1.SiteSpec{PodCIDR: "10.66.0.0/20", NodeCIDRMaskSize: ptr.To[int32](25)}),
		siteObj("huge", edgev1.SiteSpec{PodCIDR: "10.67.0.0/16", NodeCIDRMaskSize: ptr.To[int32](16)}),
		siteObj("tiny", edgev1.SiteSpec{PodCIDR: "10.68.0.0/26"}),
		siteObj("outside", edgev1.SiteSpec{PodCIDR: "10.200.0.0/20"}))
	if res := k.pass("berlin", "large", "huge", "outside"); res.RequeueAfter != 30*time.Second {
		t.Fatalf("%v", res)
	}
	if s := k.expect("berlin", "10.65.0.0/20", "True: Ready"); s.Status.IPPool != "berlin" || *s.Status.NodeCIDRMaskSize != 26 {
		t.Fatalf("%+v", s.Status)
	}
	p := k.pool("berlin")
	for field, want := range map[string]any{"cidr": "10.65.0.0/20", "blockSize": int64(26), "nodeSelector": "topology.2you.io/site == 'berlin'",
		"vxlanMode": "Always", "ipipMode": "Never", "natOutgoing": true, "disableBGPExport": nil, "disabled": nil} {
		if got := specOf(p, field); got != want {
			t.Errorf("%s: %v, want %v", field, got, want)
		}
	}
	if uses := fmt.Sprint(specOf(p, "allowedUses")); uses != "[Workload Tunnel]" || p.GetLabels()[edgev1.LabelPoolSite] != "berlin" {
		t.Errorf("uses %s, labels %v", uses, p.GetLabels())
	}
	if k.expect("large", "10.66.0.0/20", "True: Ready"); specOf(k.pool("large"), "blockSize") != int64(25) {
		t.Error("block size of the Site not used")
	}
	k.expect("huge", "", "False: InvalidBlockSize: nodeCIDRMaskSize is 16, and Calico needs 20 to 32")
	k.expect("outside", "", "False: OutsideRange: 10.200.0.0/20 is not in 10.64.0.0/10")
	k.set += "nodeCIDRMaskSize: 25\n"
	k.pass("tiny")
	k.expect("tiny", "", "False: InvalidBlockSize: a block of /25 does not fit")
	if k.pool("huge") != nil || k.pool("outside") != nil || k.pool("tiny") != nil {
		t.Error("a pool for a Site that is not Ready")
	}

	writes := k.writes
	for range 5 {
		k.pass("berlin", "large", "huge", "outside", "tiny")
	}
	if k.writes != writes {
		t.Errorf("%d writes with nothing to do", k.writes-writes)
	}
	if specOf(k.pool("berlin"), "blockSize") != int64(26) {
		t.Error("another default changed a pool that is there")
	}
}

func TestChosenRanges(t *testing.T) {
	n := node("n", "", true)
	n.Spec.PodCIDR = "10.64.48.0/26"
	n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.64.70.1"}}
	off := ipPool("off", "10.64.80.0/20", 26, "all()")
	off.Object["spec"].(map[string]any)["disabled"] = true
	k := newCluster(t, ipPool("other", "10.64.16.0/20", 26, "all()"), off, n, ipamBlock("10.64.96.0/26", "gone"),
		siteObj("given", edgev1.SiteSpec{PodCIDR: "10.64.32.0/20"}))
	k.r.Pools.DefaultRange = netip.MustParsePrefix("10.64.112.0/20")
	for _, name := range []string{"a", "b"} {
		k.make(siteObj(name, edgev1.SiteSpec{}))
	}
	k.make(siteObj("wide", edgev1.SiteSpec{PodCIDRMaskSize: ptr.To[int32](18)}))
	k.make(siteObj("toowide", edgev1.SiteSpec{PodCIDRMaskSize: ptr.To[int32](9)}))
	k.pass("a", "b", "wide", "toowide")
	k.expect("a", "10.64.128.0/20", "True: Ready") // the first beside all that is taken
	k.expect("b", "10.64.144.0/20", "True: Ready")
	k.expect("wide", "10.64.192.0/18", "True: Ready")
	k.expect("toowide", "", "False: NoFreeRange: no /9 is free in 10.64.0.0/10")

	// A range with blocks that a deleted pool has left is the last to take.
	k.set = "{pools: calico, podCIDR: 10.64.96.0/20}"
	k.make(siteObj("last", edgev1.SiteSpec{}))
	k.pass("last")
	k.expect("last", "10.64.96.0/20", "True: Ready")
	k.make(siteObj("late", edgev1.SiteSpec{}))
	k.pass("late")
	k.expect("late", "", "False: NoFreeRange")
	k.set = "pools: calico"
	k.pass("late")
	k.expect("late", "", "False: NoRange: set podCIDR in the Site, or in the ConfigMap")
}

// Whatever write is a hub's last, the next one ends with the same range and one pool.
func TestHubEndsAfterEachWrite(t *testing.T) {
	for _, spec := range []edgev1.SiteSpec{{}, {PodCIDR: "10.65.0.0/20"}} {
		for last := 1; ; last++ {
			k := newCluster(t, siteObj("berlin", spec))
			k.dieAfter = last
			_, err := k.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "berlin"}})
			chosen := getSite(t, k.c, "berlin").Status.PodCIDR
			if k.set = strings.Replace(settingsYAML, "10.64.0.0/20", "10.64.0.0/18", 1); chosen == "" { // another choice, if it chose again
				k.set = settingsYAML
			}
			k.hub()
			k.pass("berlin")
			want := "10.64.16.0/20"
			if spec.PodCIDR != "" {
				want = spec.PodCIDR
			}
			k.expect("berlin", want, "True: Ready")
			var all unstructured.UnstructuredList
			all.SetGroupVersionKind(calico.WithKind("IPPoolList"))
			if err := k.c.List(t.Context(), &all); err != nil || len(all.Items) != 1 {
				t.Fatalf("%d pools, %v", len(all.Items), err)
			}
			if err == nil { // the hub had no more to write
				if last < 4 {
					t.Fatalf("only %d writes", last-1)
				}
				break
			}
		}
	}
}

func TestPoolIsPutBack(t *testing.T) {
	k := newCluster(t, siteObj("berlin", edgev1.SiteSpec{}))
	k.pass("berlin")
	const rng = "10.64.16.0/20"
	k.expect("berlin", rng, "True: Ready")
	p := ipPool("berlin", "", 0, "")
	k.edit(p, func() {
		spec := p.Object["spec"].(map[string]any)
		spec["vxlanMode"], spec["disabled"], spec["nodeSelector"], spec["assignmentMode"] = "Never", true, "all()", "Manual"
		delete(spec, "natOutgoing")
		p.SetAnnotations(map[string]string{edgev1.AnnotationPoolDisabled: "2027-01-01T00:00:00Z"})
	})
	k.pass("berlin")
	p = k.pool("berlin")
	if len(p.GetAnnotations()) > 0 || specOf(p, "vxlanMode") != "Always" || specOf(p, "disabled") == true || specOf(p, "natOutgoing") != true ||
		specOf(p, "nodeSelector") != "topology.2you.io/site == 'berlin'" || specOf(p, "assignmentMode") != "Manual" {
		t.Fatalf("%v", p.Object["spec"])
	}
	k.set = strings.Replace(settingsYAML, "vxlanMode: Always", "vxlanMode: CrossSubnet", 1)
	if k.pass("berlin"); specOf(k.pool("berlin"), "vxlanMode") != "CrossSubnet" {
		t.Fatal("a field of all pools is not changed")
	}

	// An older hub has emptied the status, and the first free range is another by now.
	s := getSite(t, k.c, "berlin")
	s.Status = edgev1.SiteStatus{}
	if err := k.c.Status().Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	k.set = strings.Replace(settingsYAML, "10.64.0.0/20", "10.64.128.0/20", 1)
	k.pass("berlin")
	if s := k.expect("berlin", rng, "True: Ready"); s.Status.IPPool != "berlin" {
		t.Fatalf("%+v", s.Status)
	}

	// Deleted by hand; the settings no longer allow the range, but the site has it.
	if err := k.c.Delete(t.Context(), k.pool("berlin")); err != nil {
		t.Fatal(err)
	}
	k.set = "{pools: calico, podCIDR: 10.65.0.0/16, reservedCIDRs: [10.64.0.0/16]}"
	k.pass("berlin")
	if k.expect("berlin", rng, "True: Ready"); specOf(k.pool("berlin"), "cidr") != rng {
		t.Fatal("another range")
	}

	// Made again by hand with another one: a pool cannot change it.
	if err := k.c.Delete(t.Context(), k.pool("berlin")); err != nil {
		t.Fatal(err)
	}
	p = ipPool("berlin", "10.70.0.0/20", 26, "topology.2you.io/site == 'berlin'")
	k.make(p)
	k.pass("berlin")
	k.expect("berlin", rng, "False: PoolDiffers: there is an IPPool berlin with the range 10.70.0.0/20")
	k.edit(p, func() { p.SetLabels(map[string]string{edgev1.LabelPoolSite: "berlin"}) })
	k.pass("berlin")
	k.expect("berlin", rng, "False: PoolDiffers: IPPool berlin has the range 10.70.0.0/20, and the site 10.64.16.0/20")
	k.edit(p, func() {
		p.Object["spec"].(map[string]any)["cidr"], p.Object["spec"].(map[string]any)["blockSize"] = rng, int64(24)
	})
	k.pass("berlin")
	k.expect("berlin", rng, "False: PoolDiffers: IPPool berlin has the blockSize 24")
}

func TestTakeOver(t *testing.T) {
	bare := ipPool("bare", "10.68.0.0/20", 26, "topology.2you.io/site=='bare'") // fields left to Calico's defaults
	delete(bare.Object["spec"].(map[string]any), "blockSize")
	delete(bare.Object["spec"].(map[string]any), "ipipMode")
	k := newCluster(t, bare,
		ipPool("edge-berlin", "10.65.0.0/20", 26, `topology.2you.io/site == "berlin"`),
		ipPool("edge-paris", "10.66.0.0/20", 25, "topology.2you.io/site == 'paris'"),
		ipPool("edge-rome", "10.67.0.0/20", 26, "all()"),
		siteObj("berlin", edgev1.SiteSpec{PodCIDR: "10.65.0.0/20"}), siteObj("paris", edgev1.SiteSpec{PodCIDR: "10.66.0.0/20"}),
		siteObj("rome", edgev1.SiteSpec{PodCIDR: "10.67.0.0/20"}), siteObj("bare", edgev1.SiteSpec{PodCIDR: "10.68.0.0/20"}))
	before := map[string]*unstructured.Unstructured{}
	for _, name := range []string{"edge-berlin", "edge-paris", "edge-rome", "bare"} {
		before[name] = k.pool(name)
	}
	for range 2 {
		k.pass("berlin", "paris", "rome", "bare")
	}
	if s := k.expect("berlin", "10.65.0.0/20", "True: Ready"); s.Status.IPPool != "edge-berlin" {
		t.Fatalf("%+v", s.Status)
	}
	k.expect("bare", "10.68.0.0/20", "True: Ready")
	k.expect("paris", "", "False: PoolDiffers: IPPool edge-paris has the range 10.66.0.0/20, but another blockSize than the site")
	k.expect("rome", "", "False: PoolDiffers: IPPool edge-rome has the range 10.67.0.0/20, but another nodeSelector than the site")
	for name, site := range map[string]string{"edge-berlin": "berlin", "edge-paris": "", "edge-rome": "", "bare": "bare"} {
		p := k.pool(name)
		if got := p.GetLabels()[edgev1.LabelPoolSite]; got != site {
			t.Errorf("%s: label %q", name, got)
		}
		if a, b := fmt.Sprint(p.Object["spec"]), fmt.Sprint(before[name].Object["spec"]); a != b {
			t.Errorf("%s: spec %s, was %s", name, a, b)
		}
	}
	if k.pool("berlin") != nil {
		t.Error("a second pool")
	}
	// The way out for paris: the Site as the pool is.
	s := getSite(t, k.c, "paris")
	k.edit(s, func() { s.Spec.NodeCIDRMaskSize = ptr.To[int32](25) })
	k.pass("paris")
	k.expect("paris", "10.66.0.0/20", "True: Ready")
}

func TestOverlap(t *testing.T) {
	first := siteObj("first", edgev1.SiteSpec{PodCIDR: "10.70.0.0/20"})
	second := siteObj("second", edgev1.SiteSpec{PodCIDR: "10.70.8.0/24"})
	first.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
	second.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
	n := node("n", "", true)
	n.Spec.PodCIDR = "10.71.0.0/26"
	n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.72.0.1"}}
	other := ipPool("other", "10.65.0.0/16", 26, "all()")
	k := newCluster(t, other, n, first, second,
		siteObj("pool", edgev1.SiteSpec{PodCIDR: "10.65.0.0/20"}), siteObj("podcidr", edgev1.SiteSpec{PodCIDR: "10.71.0.0/20"}),
		siteObj("address", edgev1.SiteSpec{PodCIDR: "10.72.0.0/20"}), siteObj("reserved", edgev1.SiteSpec{PodCIDR: "10.64.8.0/24"}),
		siteObj("default", edgev1.SiteSpec{PodCIDR: "10.73.0.0/20"}))
	k.r.Pools.DefaultRange = netip.MustParsePrefix("10.73.0.0/16")
	k.pass("second", "first", "pool", "podcidr", "address", "reserved", "default") // the newer one first
	k.expect("first", "10.70.0.0/20", "True: Ready")
	for name, want := range map[string]string{"second": "10.70.0.0/20 of Site first", "pool": "10.65.0.0/16 of IPPool other",
		"podcidr": "10.71.0.0/26 of the podCIDR of node n", "address": "10.72.0.1/32 of the address of node n",
		"reserved": "10.64.0.0/20 of reservedCIDRs", "default": "10.73.0.0/16 of --default-pod-cidr"} {
		s := getSite(t, k.c, name)
		k.expect(name, "", fmt.Sprintf("False: Overlap: %s overlaps %s", s.Spec.PodCIDR, want))
	}
	if err := k.c.Delete(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	k.pass("pool")
	k.expect("pool", "10.65.0.0/20", "True: Ready")
}

func TestInvalidSettings(t *testing.T) {
	k := newCluster(t, siteObj("berlin", edgev1.SiteSpec{}))
	k.pass("berlin")
	k.set = "pool: calico"
	k.make(siteObj("paris", edgev1.SiteSpec{}))
	p := ipPool("berlin", "", 0, "")
	k.edit(p, func() { p.Object["spec"].(map[string]any)["vxlanMode"] = "Never" })
	k.pass("berlin", "paris")
	k.expect("berlin", "10.64.16.0/20", "True: Ready")
	k.expect("paris", "", `False: InvalidSettings: `)
	if specOf(k.pool("berlin"), "vxlanMode") != "Never" || k.pool("paris") != nil {
		t.Fatal("pools changed by settings that nobody can read")
	}

	// Turned off: pools stay, and nothing is said about them.
	k.set = ""
	k.pass("berlin", "paris")
	for _, name := range []string{"berlin", "paris"} {
		if s := getSite(t, k.c, name); ready(s, edgev1.SiteReady) != "True: Ready" || ready(s, edgev1.SiteIPPoolReady) != "" {
			t.Errorf("%+v", s.Status)
		}
	}
	if s := getSite(t, k.c, "berlin"); k.pool("berlin") == nil || s.Status.PodCIDR != "10.64.16.0/20" {
		t.Errorf("the pool is gone, or the record of it: %+v", s.Status)
	}
}

// With pools turned off, a Site keeps the pool that it has: this is no podCIDR range that a pool is in the way of.
func TestTurnedOffWithAPool(t *testing.T) {
	k := newCluster(t, siteObj("berlin", edgev1.SiteSpec{PodCIDR: "10.65.0.0/20"}))
	k.pass("berlin")
	k.set = ""
	k.r.Reserved = func(context.Context) ([]netip.Prefix, error) {
		return []netip.Prefix{netip.MustParsePrefix("10.65.0.0/20")}, nil // of Calico's pools
	}
	k.make(siteObj("paris", edgev1.SiteSpec{PodCIDR: "10.65.8.0/24"}))
	k.pass("berlin", "paris")
	if s := getSite(t, k.c, "berlin"); ready(s, edgev1.SiteReady) != "True: Ready" || ready(s, edgev1.SiteRangeConflict) != "" ||
		s.Status.PodCIDRsFree != nil || s.Status.IPPool != "berlin" {
		t.Errorf("with a pool: %+v", s.Status)
	}
	if s := getSite(t, k.c, "paris"); !strings.HasPrefix(ready(s, edgev1.SiteReady), "False: Overlap") {
		t.Errorf("without one: %+v", s.Status)
	}
}

func TestWithoutCalicoOrRights(t *testing.T) {
	forbidden := func(kind string) error {
		return apierrors.NewForbidden(schema.GroupResource{Group: calico.Group, Resource: kind}, "", errors.New("no"))
	}
	for name, tc := range map[string]struct {
		fail func(verb, kind string) error
		want string
	}{
		"no Calico": {func(verb, kind string) error {
			if kind == "IPPool" {
				return &meta.NoKindMatchError{GroupKind: calico.WithKind(kind).GroupKind()}
			}
			return nil
		}, "the cluster has no Calico"},
		"no right to make a pool": {func(verb, kind string) error {
			if verb == "create" && kind == "IPPool" {
				return forbidden("ippools")
			}
			return nil
		}, "2k8s-hub needs the rights of 2k8s-edge-calico.yaml: ippools"},
		"no right to see blocks": {func(verb, kind string) error {
			if kind == "IPAMBlock" {
				return forbidden("ipamblocks")
			}
			return nil
		}, "2k8s-hub needs the rights of 2k8s-edge-calico.yaml: ipamblocks"},
	} {
		k := newCluster(t, siteObj("berlin", edgev1.SiteSpec{}))
		k.fail = tc.fail
		k.pass("berlin")
		s := getSite(t, k.c, "berlin")
		if got := ready(s, edgev1.SiteReady); !strings.Contains(got, "False: NotAllowed: "+tc.want) {
			t.Errorf("%s: %s", name, got)
		}
		// It can go all the same.
		if err := k.c.Delete(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		if k.pass("berlin"); !k.gone("berlin") {
			t.Errorf("%s: the Site stays", name)
		}
		k.fail = nil
	}
	k := newCluster(t, siteObj("berlin", edgev1.SiteSpec{}))
	k.fail = func(verb, kind string) error { return errors.New("timeout") }
	if _, err := k.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "berlin"}}); err == nil {
		t.Error("no error, and so no other try")
	}
}

func (k *cluster) gone(site string) bool {
	k.t.Helper()
	err := k.c.Get(k.t.Context(), client.ObjectKey{Name: site}, &edgev1.Site{})
	if client.IgnoreNotFound(err) != nil {
		k.t.Fatal(err)
	}
	return err != nil
}

func (k *cluster) delete(o client.Object) {
	k.t.Helper()
	if err := k.c.Delete(k.t.Context(), o); err != nil {
		k.t.Fatal(err)
	}
}

func TestSiteGoesAfterItsNodes(t *testing.T) {
	a, b := node("a", "berlin", true), node("b", "berlin", true)
	k := newCluster(t, siteObj("berlin", edgev1.SiteSpec{}), a, b, node("elsewhere", "", true))
	k.pass("berlin")
	k.expect("berlin", "10.64.16.0/20", "True: Ready")
	block := ipamBlock("10.64.16.0/26", "a", "a", "elsewhere")
	k.make(block)
	k.make(ipamBlock("10.64.16.64/26", "b")) // no address in use
	k.make(ipamBlock("10.99.0.0/26", "elsewhere", "elsewhere"))
	k.delete(getSite(t, k.c, "berlin"))
	if res := k.pass("berlin"); res.RequeueAfter != 30*time.Second {
		t.Fatalf("%v", res)
	}
	k.expect("berlin", "10.64.16.0/20", "False: Deleting: the site is being deleted, and still has nodes: a, b")
	disabled := func() bool { return specOf(k.pool("berlin"), "disabled") == true }
	if disabled() {
		t.Fatal("the pool of nodes that are there is disabled")
	}

	k.delete(a)
	k.delete(b)
	if res := k.pass("berlin"); !disabled() || res.RequeueAfter != disabledPause {
		t.Fatalf("not disabled, or looks again after %v", res.RequeueAfter)
	}
	// A node joins just then.
	k.make(node("c", "berlin", true))
	if k.pass("berlin"); disabled() || k.pool("berlin").GetAnnotations()[edgev1.AnnotationPoolDisabled] != "" {
		t.Fatal("not enabled again")
	}
	k.expect("berlin", "10.64.16.0/20", "False: Deleting: the site is being deleted, and still has nodes: c")
	k.delete(node("c", "", true))

	k.pass("berlin")
	k.pass("berlin")
	k.expect("berlin", "10.64.16.0/20", "False: Deleting: the site is being deleted, and its IPPool berlin goes when no address of it is in use: a, elsewhere")
	// The deletion is long ago: the addresses of a node that is gone no longer count, those of another do.
	s := getSite(t, k.c, "berlin")
	k.clk.SetTime(s.DeletionTimestamp.Add(goneNodesGrace))
	k.pass("berlin")
	k.expect("berlin", "10.64.16.0/20", "False: Deleting: the site is being deleted, and its IPPool berlin goes when no address of it is in use: elsewhere")
	k.delete(block)
	if k.pass("berlin"); !k.gone("berlin") || k.pool("berlin") != nil {
		t.Fatal("the Site or its pool is still there")
	}
}

func TestSiteWithoutAPoolGoesAtOnce(t *testing.T) {
	k := newCluster(t, siteObj("berlin", edgev1.SiteSpec{}), ipPool("other", "10.65.0.0/20", 26, "all()"))
	k.set = ""
	k.pass("berlin")
	k.delete(getSite(t, k.c, "berlin"))
	if k.pass("berlin"); !k.gone("berlin") || k.pool("other") == nil {
		t.Fatal("the Site is there, or the pool of somebody else is not")
	}
	// Of another one with the finalizer of somebody else, only that is left.
	s := siteObj("paris", edgev1.SiteSpec{})
	s.Finalizers = []string{"a/b"}
	k.make(s)
	k.pass("paris")
	k.delete(getSite(t, k.c, "paris"))
	for range 2 {
		k.pass("paris")
	}
	if got := getSite(t, k.c, "paris").Finalizers; !slices.Equal(got, []string{"a/b"}) {
		t.Fatalf("finalizers %v", got)
	}
}

// Pools that random Sites get never overlap each other or what was there.
func TestRandomSites(t *testing.T) {
	k := newCluster(t, ipPool("other", "10.64.40.0/21", 26, "all()"))
	k.set = strings.Replace(settingsYAML, "/10", "/16", 1)
	var names []string
	for i := range 30 {
		spec := edgev1.SiteSpec{PodCIDRMaskSize: ptr.To(int32(20 + i%5))}
		if i%4 == 0 {
			spec = edgev1.SiteSpec{PodCIDR: fmt.Sprintf("10.64.%d.0/22", i*8)}
		}
		names = append(names, fmt.Sprintf("s%d", i))
		k.make(siteObj(names[i], spec))
	}
	k.pass(names...)
	var all unstructured.UnstructuredList
	all.SetGroupVersionKind(calico.WithKind("IPPoolList"))
	if err := k.c.List(t.Context(), &all); err != nil || len(all.Items) < 20 {
		t.Fatalf("%d pools, %v", len(all.Items), err)
	}
	for i := range all.Items {
		a, _ := rangeOf(&all.Items[i])
		if a.Overlaps(netip.MustParsePrefix("10.64.0.0/20")) {
			t.Errorf("%s is reserved", a)
		}
		for j := range i {
			if b, _ := rangeOf(&all.Items[j]); a.Overlaps(b) {
				t.Errorf("%s of %s and %s of %s", a, all.Items[i].GetName(), b, all.Items[j].GetName())
			}
		}
	}
}
