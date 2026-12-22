package virtualip

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

func edge(name, ip string, age int) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name),
		CreationTimestamp: metav1.NewTime(time.Date(2027, 1, 1, 0, -age, 0, 0, time.UTC)),
		Labels:            map[string]string{edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge}}}
	if ip != "" {
		n.Labels[edgev1.LabelVirtualIP] = ip
	}
	return n
}

func newAllocator(rng string, f interceptor.Funcs, objs ...client.Object) (*Allocator, *events.FakeRecorder) {
	rec := events.NewFakeRecorder(10)
	a := &Allocator{Client: fake.NewClientBuilder().WithScheme(nodes.Scheme()).WithObjects(objs...).WithIndex(&corev1.Node{}, indexKey, index).WithInterceptorFuncs(f).Build(),
		Recorder: rec, Retry: time.Minute}
	if rng != "" {
		a.Range = netip.MustParsePrefix(rng)
	}
	return a, rec
}

func reconcile(t *testing.T, a *Allocator, name string) (string, ctrl.Result, error) {
	t.Helper()
	res, err := a.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
	var n corev1.Node
	if gerr := a.Client.Get(t.Context(), client.ObjectKey{Name: name}, &n); client.IgnoreNotFound(gerr) != nil {
		t.Fatal(gerr)
	}
	return n.Labels[edgev1.LabelVirtualIP], res, err
}

func TestAllocate(t *testing.T) {
	core := edge("core", "", 9)
	delete(core.Labels, edgev1.LabelEdgeAgent)
	a, rec := newAllocator("198.18.0.0/29", interceptor.Funcs{}, core,
		edge("new", "", 0), edge("kept", "198.18.0.2", 5),
		edge("elder", "198.18.0.3", 5), edge("twin", "198.18.0.3", 1),
		edge("outside", "10.0.0.1", 5), edge("probe", "198.18.0.0", 5), edge("last", "198.18.0.7", 5), edge("junk", "x", 5),
		edge("late", "", 0))
	for _, c := range []struct{ name, want string }{
		{"new", "198.18.0.1"}, {"kept", "198.18.0.2"}, {"elder", "198.18.0.3"}, {"twin", "198.18.0.4"},
		{"outside", "198.18.0.5"}, {"probe", "198.18.0.6"}, {"last", "198.18.0.7"}, {"core", ""}, {"gone", ""},
		{"new", "198.18.0.1"}, // again
	} {
		if got, res, err := reconcile(t, a, c.name); got != c.want || err != nil || res.RequeueAfter != 0 {
			t.Errorf("%s: %q, %v, %v; want %q", c.name, got, res, err, c.want)
		}
	}
	if got, res, err := reconcile(t, a, "late"); got != "" || err != nil || res.RequeueAfter != time.Minute {
		t.Errorf("a full range: %q, %v, %v", got, res, err)
	}
	select {
	case <-rec.Events:
	default:
		t.Error("no event for a node without an address")
	}
}

func TestSwitchedOff(t *testing.T) {
	a, _ := newAllocator("", interceptor.Funcs{}, edge("a", "198.18.0.1", 0), edge("b", "", 0))
	for _, n := range []string{"a", "b"} {
		if got, _, err := reconcile(t, a, n); got != "" || err != nil {
			t.Errorf("%s: %q, %v", n, got, err)
		}
	}
}

// A write whose answer is lost keeps its address, which no other node gets meanwhile.
func TestAssumed(t *testing.T) {
	fail := true
	a, _ := newAllocator("198.18.0.0/24", interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
		if fail {
			return errors.New("timeout")
		}
		return c.Patch(ctx, o, p, opts...)
	}}, edge("a", "", 0), edge("b", "", 0))
	if _, _, err := reconcile(t, a, "a"); err == nil {
		t.Fatal("no error")
	}
	fail = false
	if got, _, _ := reconcile(t, a, "b"); got != "198.18.0.2" {
		t.Errorf("b got %q", got)
	}
	if got, _, _ := reconcile(t, a, "a"); got != "198.18.0.1" {
		t.Errorf("a got %q", got)
	}
}
