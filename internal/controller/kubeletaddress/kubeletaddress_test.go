package kubeletaddress

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

func edge(name string, ips ...string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge}}}
	setAddresses(n, ips...)
	n.Status.DaemonEndpoints.KubeletEndpoint.Port = edgev1.KubeletPort
	return n
}

func setAddresses(n *corev1.Node, ips ...string) {
	n.Status.Addresses = nil
	for _, ip := range ips {
		n.Status.Addresses = append(n.Status.Addresses, corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: ip})
	}
}

type env struct {
	*testing.T
	r   *Reconciler
	rec *events.FakeRecorder
}

func newEnv(t *testing.T, objs ...client.Object) *env {
	rec := events.NewFakeRecorder(20)
	c := fake.NewClientBuilder().WithScheme(nodes.Scheme()).WithObjects(objs...).WithStatusSubresource(&corev1.Node{}).WithIndex(&corev1.Node{}, indexKey, index).Build()
	return &env{t, &Reconciler{Client: c, Recorder: rec, Port: edgev1.KubeletPort}, rec}
}

// reconcile returns the node's condition and the number of its new events.
func (e *env) reconcile(name string) (*corev1.NodeCondition, int) {
	e.Helper()
	if _, err := e.r.Reconcile(e.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}); err != nil {
		e.Fatal(err)
	}
	n := len(e.rec.Events)
	for range n {
		<-e.rec.Events
	}
	return nodes.Condition(e.node(name), edgev1.ConditionEdgeKubeletUnreachable), n
}

func (e *env) node(name string) *corev1.Node {
	e.Helper()
	var n corev1.Node
	if err := e.r.Client.Get(e.Context(), client.ObjectKey{Name: name}, &n); client.IgnoreNotFound(err) != nil {
		e.Fatal(err)
	}
	return &n
}

func (e *env) report(name string, change func(*corev1.Node)) {
	e.Helper()
	n := e.node(name)
	change(n)
	if err := e.r.Client.Status().Update(e.Context(), n); err != nil {
		e.Fatal(err)
	}
}

func TestShared(t *testing.T) {
	core := edge("core", "10.0.0.1")
	delete(core.Labels, edgev1.LabelEdgeAgent)
	e := newEnv(t, core, edge("a", "10.0.0.1"), edge("b", "::ffff:10.0.0.1"), edge("c", "10.0.0.2", "10.0.0.1"), edge("new"))
	for _, name := range []string{"a", "b"} {
		c, n := e.reconcile(name)
		if c == nil || c.Status != corev1.ConditionTrue || c.Reason != edgev1.ReasonAddressShared || !strings.Contains(c.Message, "10.0.0.1 ") || !strings.HasSuffix(c.Message, ": a, b") || n != 1 {
			t.Errorf("%s: %+v, %d events", name, c, n)
		}
		if _, n := e.reconcile(name); n != 0 {
			t.Errorf("%s: %d events with no change", name, n)
		}
	}
	for _, name := range []string{"core", "c", "new", "gone"} { // c's second address does not count
		if c, n := e.reconcile(name); c != nil || n != 0 {
			t.Errorf("%s: %+v, %d events", name, c, n)
		}
	}
	e.report("b", func(n *corev1.Node) { setAddresses(n, "10.0.0.3") })
	for _, name := range []string{"a", "b"} {
		if c, n := e.reconcile(name); c == nil || c.Status != corev1.ConditionFalse || c.Reason != edgev1.ReasonReachable || n != 0 {
			t.Errorf("%s afterwards: %+v, %d events", name, c, n)
		}
	}
}

func TestOtherPort(t *testing.T) {
	e := newEnv(t, edge("a", "10.0.0.1"))
	since := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	e.report("a", func(n *corev1.Node) {
		n.Status.DaemonEndpoints.KubeletEndpoint.Port = 0
		n.Status.Conditions = []corev1.NodeCondition{{Type: edgev1.ConditionEdgeKubeletUnreachable, Status: corev1.ConditionTrue, Reason: "x", LastTransitionTime: since}}
	})
	c, n := e.reconcile("a")
	if c.Status != corev1.ConditionTrue || c.Reason != edgev1.ReasonOtherPort || !strings.Contains(c.Message, "10250") || !strings.Contains(c.Message, "10450") || n != 1 {
		t.Errorf("%+v, %d events", c, n)
	}
	if !c.LastTransitionTime.Equal(&since) {
		t.Errorf("a new reason is no transition: %s", c.LastTransitionTime)
	}
}

// Those that had or have the address are looked at again too.
func TestEnqueue(t *testing.T) {
	now := edge("a", "10.0.0.2")
	e := newEnv(t, now, edge("b", "10.0.0.1"), edge("c", "10.0.0.2"), edge("d", "10.0.0.3"))
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer q.ShutDown()
	e.r.enqueue(t.Context(), q, now, edge("a", "10.0.0.1"))
	got := map[string]bool{}
	for q.Len() > 0 {
		r, _ := q.Get()
		got[r.Name] = true
		q.Done(r)
	}
	if len(got) != 3 || !got["a"] || !got["b"] || !got["c"] {
		t.Errorf("%v", got)
	}
	if says(now) == says(edge("a", "10.0.0.1")) || says(now) != says(edge("other", "10.0.0.2")) {
		t.Error("changes seen wrongly")
	}
}
