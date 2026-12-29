package endpointzone

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/flowcontrol"
	"k8s.io/client-go/util/workqueue"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

func edge(name, zone string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge}}}
	nodes.SetLabel(n, corev1.LabelTopologyZone, zone)
	return n
}

// kubeEdge is a node of KubeEdge.
func kubeEdge(name, zone string) *corev1.Node {
	n := edge(name, zone)
	delete(n.Labels, edgev1.LabelEdgeAgent)
	n.Labels[edgev1.LabelEdgeRole] = ""
	return n
}

// service returns a Service with a slice; an endpoint is "node" or "node/zone".
func service(name string, endpoints ...string) []client.Object {
	s := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name + "-x",
		Labels: map[string]string{discoveryv1.LabelServiceName: name, discoveryv1.LabelManagedBy: managedBy}}}
	for _, e := range endpoints {
		node, zone, ok := strings.Cut(e, "/")
		ep := discoveryv1.Endpoint{Addresses: []string{"10.0.0.1"}, NodeName: &node}
		if ok {
			ep.Zone = &zone
		}
		s.Endpoints = append(s.Endpoints, ep)
	}
	return []client.Object{&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}}, s}
}

type env struct {
	*testing.T
	r       *Reconciler
	c       client.Client
	clock   *clocktesting.FakePassiveClock
	rec     *events.FakeRecorder
	patches int
	// paged gives the slices one by one.
	paged bool
	// listErr and patchErr are what the apiserver answers.
	listErr  error
	patchErr map[string]error
}

func newEnv(t *testing.T, objs ...[]client.Object) *env {
	e := &env{T: t, clock: clocktesting.NewFakePassiveClock(time.Now()), rec: events.NewFakeRecorder(20)}
	b := fake.NewClientBuilder().WithScheme(nodes.Scheme())
	for _, o := range objs {
		b.WithObjects(o...)
	}
	e.c = b.WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			slices, ok := l.(*discoveryv1.EndpointSliceList)
			if ok && e.listErr != nil {
				return e.listErr
			}
			if err := c.List(ctx, l, opts...); err != nil || !ok || !e.paged {
				return err
			}
			at, _ := strconv.Atoi((&client.ListOptions{}).ApplyOptions(opts).Continue)
			if at+1 < len(slices.Items) {
				slices.Continue = strconv.Itoa(at + 1)
			}
			slices.Items = slices.Items[at : at+1]
			return nil
		},
		Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
			e.patches++
			if err := e.patchErr[o.GetName()]; err != nil {
				return err
			}
			return c.Patch(ctx, o, p, opts...)
		},
	}).Build()
	e.r = &Reconciler{Client: e.c, Slices: e.c, Recorder: e.rec, Limiter: flowcontrol.NewFakeAlwaysRateLimiter(), Clock: e.clock}
	e.r.changed.Store(true)
	return e
}

// look returns when the next look is due, and the number of patches.
func (e *env) look() (time.Duration, int) {
	e.Helper()
	before := e.patches
	res, err := e.r.Reconcile(e.Context(), ctrl.Request{})
	if err != nil {
		e.Fatal(err)
	}
	return res.RequeueAfter, e.patches - before
}

func (e *env) refreshed(name string) string {
	e.Helper()
	var s corev1.Service
	if err := e.c.Get(e.Context(), client.ObjectKey{Namespace: "default", Name: name}, &s); err != nil {
		e.Fatal(err)
	}
	return s.Annotations[edgev1.AnnotationZonesRefreshed]
}

// correct does what Kubernetes does.
func (e *env) correct(name, zone string) {
	e.Helper()
	var s discoveryv1.EndpointSlice
	if err := e.c.Get(e.Context(), client.ObjectKey{Namespace: "default", Name: name + "-x"}, &s); err != nil {
		e.Fatal(err)
	}
	for i := range s.Endpoints {
		s.Endpoints[i].Zone = ptr.To(zone)
	}
	if err := e.c.Update(e.Context(), &s); err != nil {
		e.Fatal(err)
	}
}

func TestWhichServices(t *testing.T) {
	foreign := service("foreign", "a/old")
	foreign[1].GetLabels()[discoveryv1.LabelManagedBy] = "someone-else"
	unmanaged := service("unmanaged", "a/old")
	delete(unmanaged[1].GetLabels(), discoveryv1.LabelManagedBy)
	e := newEnv(t, []client.Object{edge("a", "berlin"), edge("none", ""), kubeEdge("ke", "berlin")},
		service("joined", "a", "a"), service("moved", "a/berlin", "a/old"), service("left", "none/old"),
		service("right", "a/berlin", "none"), service("kubeedge", "ke/old"), service("gone", "gone/old"), foreign, unmanaged)
	if next, n := e.look(); next != retry || n != 3 {
		t.Errorf("%d patches, next in %s", n, next)
	}
	for name, want := range map[string]bool{"joined": true, "moved": true, "left": true, "right": false, "kubeedge": false, "gone": false, "foreign": false, "unmanaged": false} {
		if got := e.refreshed(name) != ""; got != want {
			t.Errorf("%s touched: %t", name, got)
		}
	}
}

func TestNothingToCorrect(t *testing.T) {
	e := newEnv(t, []client.Object{edge("a", "berlin")}, service("web", "a/berlin"))
	if next, n := e.look(); next != retry || n != 0 { // once more
		t.Errorf("%d patches, next in %s", n, next)
	}
	if next, n := e.look(); next != 0 || n != 0 {
		t.Errorf("%d patches at the second look, next in %s", n, next)
	}
}

func TestPages(t *testing.T) {
	e := newEnv(t, []client.Object{edge("a", "berlin")}, service("one", "a/old"), service("two", "a/berlin"), service("three", "a/old"))
	e.paged = true
	if _, n := e.look(); n != 2 {
		t.Errorf("%d patches", n)
	}
}

func TestUntilItIsRight(t *testing.T) {
	e := newEnv(t, []client.Object{edge("a", "berlin")}, service("web", "a/old"))
	next, _ := e.look()
	first := e.refreshed("web")
	e.clock.SetTime(e.clock.Now().Add(next))
	if next, n := e.look(); next != 2*retry || n != 1 || e.refreshed("web") == first {
		t.Fatalf("%d patches, next in %s: %s after %s", n, next, e.refreshed("web"), first)
	}
	e.correct("web", "berlin")
	if next, n := e.look(); next != 0 || n != 0 {
		t.Fatalf("goes on: %d patches, next in %s", n, next)
	}
}

func TestGivesUp(t *testing.T) {
	e := newEnv(t, []client.Object{edge("a", "berlin"), edge("b", "berlin")}, service("web", "a/old"), service("db", "a/old"))
	var took time.Duration
	for {
		next, n := e.look()
		if next == 0 {
			if n != 0 {
				t.Error("touched at the end")
			}
			break
		}
		if n != 2 {
			t.Fatalf("%d patches", n)
		}
		took += next
	}
	if took < 10*time.Minute || took > 11*time.Minute {
		t.Errorf("gave up after %s", took)
	}
	if len(e.rec.Events) != 1 {
		t.Fatalf("%d events", len(e.rec.Events))
	}
	if ev := <-e.rec.Events; !strings.Contains(ev, edgev1.ReasonEndpointZonesOutdated) || !strings.Contains(ev, "default/db, default/web") {
		t.Error(ev)
	}
	e.r.changed.Store(true) // the next change starts anew
	if next, n := e.look(); next != retry || n != 2 {
		t.Errorf("%d patches, next in %s", n, next)
	}
}

func TestErrors(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "x"}, "", nil)
	e := newEnv(t, []client.Object{edge("a", "berlin"), edge("b", "berlin")}, service("web", "a/old"), service("db", "a/old"), service("gone", "a/old"), service("other", "b/old"))
	e.listErr = forbidden
	for range 10 { // however long it takes
		if next, n := e.look(); next != rightsRetry || n != 0 || !e.r.lacksRights {
			t.Errorf("without the right to list: %d patches, next in %s", n, next)
		}
	}
	e.listErr = apierrors.NewServiceUnavailable("x")
	if _, err := e.r.Reconcile(t.Context(), ctrl.Request{}); err == nil {
		t.Error("an error that passes is forgotten")
	}
	e.listErr = nil
	e.patchErr = map[string]error{"web": forbidden, "gone": apierrors.NewNotFound(schema.GroupResource{Resource: "services"}, "gone")}
	if next, n := e.look(); next != retry || n != 4 || e.r.lacksRights || e.refreshed("db") == "" {
		t.Errorf("with Services that cannot be patched: %d patches, next in %s", n, next)
	}
	e.correct("db", "berlin")
	e.correct("gone", "berlin")
	for next, n := e.look(); next != 0; next, n = e.look() {
		if n != 2 {
			t.Fatalf("%d patches", n)
		}
	}
	if len(e.rec.Events) != 2 {
		t.Fatalf("%d events", len(e.rec.Events))
	}
	for range 2 {
		ev := <-e.rec.Events
		if web := strings.Contains(ev, "default/web could not be patched"); web == strings.Contains(ev, "default/other") || strings.Contains(ev, "default/db") {
			t.Error(ev)
		}
	}
}

func TestCut(t *testing.T) {
	if got := cut("a" + strings.Repeat("é", 600)); len(got) != 1023 || !utf8.ValidString(got) {
		t.Errorf("%d bytes", len(got))
	}
	if got := cut("short"); got != "short" {
		t.Error(got)
	}
}

func TestWakes(t *testing.T) {
	e := newEnv(t)
	h := e.r.handler()
	update := func(old, now *corev1.Node) func(queue) {
		return func(q queue) { h.Update(t.Context(), event.UpdateEvent{ObjectOld: old, ObjectNew: now}, q) }
	}
	create := func(n *corev1.Node) func(queue) {
		return func(q queue) { h.Create(t.Context(), event.CreateEvent{Object: n}, q) }
	}
	ready := edge("a", "berlin")
	ready.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	for name, c := range map[string]struct {
		do   func(queue)
		want bool
	}{
		"start":                {create(edge("a", "berlin")), true},
		"start, KubeEdge":      {create(kubeEdge("a", "berlin")), false},
		"joins a site":         {update(edge("a", ""), edge("a", "berlin")), true},
		"leaves it":            {update(edge("a", "berlin"), edge("a", "")), true},
		"moves":                {update(edge("a", "berlin"), edge("a", "paris")), true},
		"converted":            {update(kubeEdge("a", "berlin"), edge("a", "berlin")), true},
		"back to KubeEdge":     {update(edge("a", "berlin"), kubeEdge("a", "paris")), false},
		"KubeEdge moves":       {update(kubeEdge("a", "berlin"), kubeEdge("a", "paris")), false},
		"something else of it": {update(edge("a", "berlin"), ready), false},
	} {
		q := &waiting{}
		e.r.changed.Store(false)
		c.do(q)
		if got := q.after == settle; got != c.want || e.r.changed.Load() != c.want {
			t.Errorf("%s: woken %t", name, got)
		}
	}
}

// waiting is a queue that keeps the delay.
type waiting struct {
	workqueue.TypedRateLimitingInterface[reconcile.Request]
	after time.Duration
}

func (q *waiting) AddAfter(_ reconcile.Request, d time.Duration) { q.after = d }

// large is 1000 nodes that have all changed their zones, with the pods of 20 DaemonSets.
func large(t *testing.T) *env {
	var ns []client.Object
	var objs [][]client.Object
	for i := range 1000 {
		ns = append(ns, edge(fmt.Sprint("n", i), "berlin"))
	}
	for s := range 20 {
		var all []client.Object
		for i := 0; i < 1000; i += 100 { // as many endpoints as Kubernetes puts into a slice
			var on []string
			for j := range 100 {
				on = append(on, fmt.Sprintf("n%d/old", i+j))
			}
			one := service(fmt.Sprint("ds", s), on...)
			one[1].SetName(fmt.Sprintf("ds%d-%d", s, i))
			if i > 0 {
				one = one[1:]
			}
			all = append(all, one...)
		}
		objs = append(objs, all)
	}
	return newEnv(t, append(objs, ns)...)
}

// TestLarge: the patches go by the number of Services, not of nodes.
func TestLarge(t *testing.T) {
	e := large(t)
	wrong, err := e.r.look(t.Context())
	if err != nil || len(wrong) != 20 || len(wrong[client.ObjectKey{Namespace: "default", Name: "ds0"}]) != 1000 {
		t.Fatalf("%d Services, %v", len(wrong), err)
	}
	if _, n := e.look(); n != 20 {
		t.Errorf("%d patches", n)
	}
}
