package hub

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

const debounce = 60 * time.Millisecond

// reconnectDebounce is long enough for an edge to come back within it on a busy machine.
const reconnectDebounce = 2 * time.Second

func node(name string, conds ...corev1.NodeCondition) *corev1.Node {
	n := otherNode(name, conds...)
	n.Labels = map[string]string{edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge}
	return n
}

// otherNode is no 2k8s-edge node.
func otherNode(name string, conds ...corev1.NodeCondition) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{Conditions: conds}}
}

// autonomous is a node labelled with its autonomy.
func autonomous(name, seconds string, conds ...corev1.NodeCondition) *corev1.Node {
	n := node(name, conds...)
	n.Labels[edgev1.AnnotationAutonomySeconds] = seconds
	return n
}

// edgeConnected returns name's EdgeConnected, zero if it has none.
func edgeConnected(c *fake.Clientset, name string) corev1.NodeCondition {
	n, err := c.CoreV1().Nodes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return corev1.NodeCondition{}
	}
	return edgeCondition(n)
}

// edgeIs reports whether name's EdgeConnected has status.
func edgeIs(c *fake.Clientset, name string, status corev1.ConditionStatus) func() bool {
	return func() bool { return edgeConnected(c, name).Status == status }
}

func patches(c *fake.Clientset) int {
	n := 0
	for _, a := range c.Actions() {
		if a.GetVerb() == "patch" {
			n++
		}
	}
	return n
}

// writesAndGets counts the calls made for single nodes.
func writesAndGets(c *fake.Clientset) int {
	n := 0
	for _, a := range c.Actions() {
		if a.GetVerb() != "list" {
			n++
		}
	}
	return n
}

// onlyNodeReadsAndStatusPatches fails if the hub wrote anything but Node status.
func onlyNodeReadsAndStatusPatches(t *testing.T, c *fake.Clientset) {
	t.Helper()
	for _, a := range c.Actions() {
		switch {
		case a.GetVerb() == "list" && a.GetResource().Resource == "nodes":
		case a.GetVerb() == "get" && a.GetResource().Resource == "nodes":
		case a.GetVerb() == "patch" && a.GetResource().Resource == "nodes" && a.GetSubresource() == "status":
		default:
			t.Errorf("unexpected API call %s %s/%s", a.GetVerb(), a.GetResource().Resource, a.GetSubresource())
		}
	}
}

func condHub(t *testing.T, p *pki, name string, c *fake.Clientset) *testHub {
	return debouncedHub(t, p, name, c, debounce)
}

func debouncedHub(t *testing.T, p *pki, name string, c *fake.Clientset, d time.Duration) *testHub {
	return startHub(t, p, name, hubOpts{client: c, cond: &ConditionWriter{Client: c, Debounce: d}})
}

func TestEdgeConnectedWrittenAfterDebounce(t *testing.T) {
	p := newPKI(t)
	c := fake.NewClientset(node("edge-1"))
	a := condHub(t, p, "core-a", c)
	nodeEdge(t, p, a, "edge-1")
	if patches(c) != 0 {
		t.Fatal("written before the debounce")
	}
	eventually(t, func() bool {
		cond := edgeConnected(c, "edge-1")
		return cond.Status == corev1.ConditionTrue && cond.Reason == ReasonTunnelUp
	})
	time.Sleep(3 * debounce)
	if patches(c) != 1 {
		t.Fatalf("patches %d", patches(c))
	}
	onlyNodeReadsAndStatusPatches(t, c)
}

func TestShortOutageNotWritten(t *testing.T) {
	p := newPKI(t)
	c := fake.NewClientset(node("edge-1", corev1.NodeCondition{Type: ConditionEdgeConnected, Status: corev1.ConditionTrue, Reason: ReasonTunnelUp}))
	a := debouncedHub(t, p, "core-a", c, reconnectDebounce)
	s := nodeEdge(t, p, a, "edge-1")
	s.Close()
	eventually(t, func() bool { return !a.HasTunnel("edge-1") })
	nodeEdge(t, p, a, "edge-1")
	time.Sleep(3 * reconnectDebounce / 2)
	if patches(c) != 0 {
		t.Fatalf("short outage written: %d patches", patches(c))
	}
}

func TestTunnelLostThenAutonomyExpires(t *testing.T) {
	p := newPKI(t)
	c := fake.NewClientset(autonomous("edge-1", "2"))
	a := condHub(t, p, "core-a", c)
	s := nodeEdge(t, p, a, "edge-1")
	eventually(t, edgeIs(c, "edge-1", corev1.ConditionTrue))
	s.Close()
	var lost metav1.Time
	eventually(t, func() bool {
		cond := edgeConnected(c, "edge-1")
		if cond.Reason != ReasonAutonomous {
			return false
		}
		lost = cond.LastTransitionTime
		return cond.Status == corev1.ConditionFalse && strings.Contains(cond.Message, "autonomy left")
	})
	eventually(t, func() bool { return edgeConnected(c, "edge-1").Reason == ReasonAutonomyExpired })
	cond := edgeConnected(c, "edge-1")
	if cond.Status != corev1.ConditionFalse || !cond.LastTransitionTime.Equal(&lost) {
		t.Fatalf("expired condition %+v, lost at %v", cond, lost)
	}
	if patches(c) != 3 {
		t.Fatalf("patches %d", patches(c))
	}
}

func TestHubRestartRewritesNothing(t *testing.T) {
	p := newPKI(t)
	c := fake.NewClientset(node("edge-1"))
	a, b := debouncedHub(t, p, "core-a", c, reconnectDebounce), debouncedHub(t, p, "core-b", c, reconnectDebounce)
	mesh(a, b)
	nodeEdge(t, p, a, "edge-1")
	eventually(t, edgeIs(c, "edge-1", corev1.ConditionTrue))
	eventually(t, holderIs(b, "edge-1", "core-a"))
	a.Close() // a restarts; the edge is back on b within the debounce
	nodeEdge(t, p, b, "edge-1")
	time.Sleep(3 * reconnectDebounce / 2)
	if patches(c) != 1 {
		t.Fatalf("restart rewrote EdgeConnected: %d patches", patches(c))
	}
	onlyNodeReadsAndStatusPatches(t, c)
}

func TestHubGoneUnheldWrittenByResponsible(t *testing.T) {
	p := newPKI(t)
	c := fake.NewClientset(node("edge-1"))
	a, b := condHub(t, p, "core-a", c), condHub(t, p, "core-b", c)
	mesh(a, b)
	nodeEdge(t, p, a, "edge-1")
	eventually(t, holderIs(b, "edge-1", "core-a"))
	a.Close() // the edge does not come back: b, now the lowest live hub, writes False
	eventually(t, edgeIs(c, "edge-1", corev1.ConditionFalse))
	if got := b.nodeUp(t); got != "edge-1=0" {
		t.Fatalf("responsible hub does not report the node down: %q", got)
	}
}

func stubWriter(t *testing.T, c *fake.Clientset, r role, w *ConditionWriter) *ConditionWriter {
	w.Client = c
	w.start(func(string) role { return r }, quiet)
	t.Cleanup(w.stop)
	return w
}

func TestReconcileSkips(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientset(node("edge-1"))
	if _, err := stubWriter(t, c, roleNone, &ConditionWriter{}).reconcile(ctx, "edge-1"); err != nil || writesAndGets(c) != 0 {
		t.Errorf("not ours: %v, %d calls", err, writesAndGets(c))
	}
	if _, err := stubWriter(t, c, roleHolder, &ConditionWriter{}).reconcile(ctx, "gone"); err != nil || patches(c) != 0 {
		t.Errorf("missing node: %v", err)
	}
}

func TestReconcileExpiredOutage(t *testing.T) {
	old := metav1.NewTime(time.Now().Add(-48 * time.Hour).Truncate(time.Second))
	c := fake.NewClientset(autonomous("edge-1", "86400", corev1.NodeCondition{Type: ConditionEdgeConnected,
		Status: corev1.ConditionFalse, Reason: ReasonAutonomous, LastTransitionTime: old}))
	w := stubWriter(t, c, roleUnheld, &ConditionWriter{})
	for range 2 { // the second finds it expired already
		if again, err := w.reconcile(context.Background(), "edge-1"); err != nil || again != 0 {
			t.Fatal(again, err)
		}
	}
	cond := edgeConnected(c, "edge-1")
	if cond.Reason != ReasonAutonomyExpired || !cond.LastTransitionTime.Equal(&old) || patches(c) != 1 {
		t.Fatalf("%+v, %d patches", cond, patches(c))
	}
}

func TestReconcileAutonomousNotRewritten(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientset(autonomous("edge-1", "86400"))
	w := stubWriter(t, c, roleUnheld, &ConditionWriter{})
	if _, err := w.reconcile(ctx, "edge-1"); err != nil {
		t.Fatal(err)
	}
	again, err := w.reconcile(ctx, "edge-1")
	if err != nil || patches(c) != 1 {
		t.Fatalf("rewritten: %v, %d", err, patches(c))
	}
	if again < 24*time.Hour-time.Minute || again > 24*time.Hour+time.Minute {
		t.Fatalf("expiry in %v", again)
	}
}

func TestConditionWriteRetried(t *testing.T) {
	c := fake.NewClientset(node("edge-1"))
	var fails atomic.Int32
	c.PrependReactor("*", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		if fails.Add(1) <= 3 {
			return true, nil, errors.New("apiserver down")
		}
		return false, nil, nil
	})
	stubWriter(t, c, roleHolder, &ConditionWriter{Debounce: time.Millisecond}).changed("edge-1")
	eventually(t, edgeIs(c, "edge-1", corev1.ConditionTrue))
}

func TestResyncCorrectsWhatNoHubSaw(t *testing.T) {
	up := corev1.NodeCondition{Type: ConditionEdgeConnected, Status: corev1.ConditionTrue}
	c := fake.NewClientset(node("edge-1", up), otherNode("core-a")) // edge-1 was lost while no hub ran
	stubWriter(t, c, roleUnheld, &ConditionWriter{Resync: 20 * time.Millisecond})
	eventually(t, edgeIs(c, "edge-1", corev1.ConditionFalse))
	if edgeConnected(c, "core-a").Status != "" {
		t.Fatal("condition written on a node that is no edge")
	}

	// The holder corrects what a hub cut off from it wrote.
	down := corev1.NodeCondition{Type: ConditionEdgeConnected, Status: corev1.ConditionFalse, Reason: ReasonAutonomous}
	c = fake.NewClientset(node("edge-1", down))
	stubWriter(t, c, roleHolder, &ConditionWriter{Resync: 20 * time.Millisecond})
	eventually(t, edgeIs(c, "edge-1", corev1.ConditionTrue))

	c = fake.NewClientset(node("edge-1", up))
	stubWriter(t, c, roleNone, &ConditionWriter{Resync: time.Millisecond})
	time.Sleep(20 * time.Millisecond)
	if patches(c) != 0 {
		t.Fatal("another hub's node written")
	}
}

// KubeEdge runs the node again: its tunnel is not down, it has none.
func TestConditionLeavesWithTheEdgeLabel(t *testing.T) {
	p := newPKI(t)
	c := fake.NewClientset(node("edge-1"))
	a := condHub(t, p, "core-a", c)
	s := nodeEdge(t, p, a, "edge-1")
	eventually(t, edgeIs(c, "edge-1", corev1.ConditionTrue))
	ready := corev1.NodeCondition{Type: corev1.NodeReady, Status: corev1.ConditionTrue}
	if _, err := c.CoreV1().Nodes().Update(context.Background(), otherNode("edge-1", ready), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	s.Close() // node.sh has taken the condition off already
	eventually(t, func() bool { return a.nodeUp(t) == "" })
	if patches(c) != 1 || edgeConnected(c, "edge-1").Status != "" {
		t.Fatalf("%d patches, %+v", patches(c), edgeConnected(c, "edge-1"))
	}

	// One that an older hub has left there.
	down := corev1.NodeCondition{Type: ConditionEdgeConnected, Status: corev1.ConditionFalse, Reason: ReasonAutonomous}
	c = fake.NewClientset(otherNode("edge-1", ready, down))
	w := stubWriter(t, c, roleUnheld, &ConditionWriter{Resync: 20 * time.Millisecond})
	eventually(t, func() bool { return edgeIs(c, "edge-1", "")() && len(w.edges()) == 0 })
	n, err := c.CoreV1().Nodes().Get(context.Background(), "edge-1", metav1.GetOptions{})
	if err != nil || len(n.Status.Conditions) != 1 || n.Status.Conditions[0].Type != corev1.NodeReady {
		t.Fatalf("%v, conditions %+v", err, n.Status.Conditions)
	}
	onlyNodeReadsAndStatusPatches(t, c)
}

func TestConditionWriterStop(t *testing.T) {
	c := fake.NewClientset(node("edge-1"))
	w := stubWriter(t, c, roleHolder, &ConditionWriter{Debounce: 5 * time.Millisecond})
	w.changed("edge-1")
	w.stop()
	w.changed("edge-1")
	time.Sleep(30 * time.Millisecond)
	if writesAndGets(c) != 0 {
		t.Fatal("written after stop")
	}
}

func TestDebounceRestartsOnEachChange(t *testing.T) {
	c := fake.NewClientset(node("edge-1"))
	w := stubWriter(t, c, roleHolder, &ConditionWriter{Debounce: 200 * time.Millisecond})
	for range 5 {
		w.changed("edge-1")
		time.Sleep(60 * time.Millisecond)
	}
	if writesAndGets(c) != 0 {
		t.Fatal("reconciled before the state held")
	}
	eventually(t, func() bool { return patches(c) == 1 })
}

func TestAutonomyWithoutALimit(t *testing.T) {
	year := metav1.NewTime(time.Now().Add(-365 * 24 * time.Hour).Truncate(time.Second))
	c := fake.NewClientset(node("edge-1", corev1.NodeCondition{Type: ConditionEdgeConnected, Status: corev1.ConditionFalse,
		Reason: ReasonAutonomyExpired, LastTransitionTime: year})) // of a limit since removed
	w := stubWriter(t, c, roleUnheld, &ConditionWriter{})
	for range 2 {
		if again, err := w.reconcile(context.Background(), "edge-1"); err != nil || again != 0 {
			t.Fatal(again, err)
		}
	}
	cond := edgeConnected(c, "edge-1")
	if cond.Reason != ReasonAutonomous || strings.Contains(cond.Message, "left") || !cond.LastTransitionTime.Equal(&year) || patches(c) != 1 {
		t.Fatalf("%+v, %d patches", cond, patches(c))
	}
}

func TestAutonomyIsTheNodes(t *testing.T) {
	down := corev1.NodeCondition{Type: ConditionEdgeConnected, Status: corev1.ConditionFalse,
		Reason: ReasonAutonomous, LastTransitionTime: metav1.NewTime(time.Now().Add(-2 * time.Hour))}
	for seconds, want := range map[string]string{
		"3600": ReasonAutonomyExpired, "0": ReasonAutonomyExpired,
		"172800": ReasonAutonomous, "9223372036854775807": ReasonAutonomous,
	} {
		c, again := wanted(autonomous("edge-1", seconds, down), roleUnheld)
		if c.Reason != want || (again > 0) != (want == ReasonAutonomous) {
			t.Errorf("autonomy %s: %s, again in %v", seconds, c.Reason, again)
		}
	}
	// Raised after it expired: the resync takes the expiry back.
	down.Reason = ReasonAutonomyExpired
	cs := fake.NewClientset(autonomous("edge-1", "172800", down))
	stubWriter(t, cs, roleUnheld, &ConditionWriter{Resync: 20 * time.Millisecond})
	eventually(t, func() bool { return edgeConnected(cs, "edge-1").Reason == ReasonAutonomous })
}

// A node lost before this hub started is reported down until its Node is deleted.
func TestDownNodeMetricFollowsNodes(t *testing.T) {
	down := corev1.NodeCondition{Type: ConditionEdgeConnected, Status: corev1.ConditionFalse,
		Reason: ReasonAutonomous, LastTransitionTime: metav1.Now()}
	c := fake.NewClientset(node("edge-1", down), otherNode("core-a"))
	p := newPKI(t)
	a := condHub(t, p, "core-a", c) // its resync is minutes away
	b := startHub(t, p, "core-b", hubOpts{client: c, cond: &ConditionWriter{Client: c, Resync: 20 * time.Millisecond}})
	mesh(a, b)
	eventually(t, func() bool { return a.nodeUp(t) == "edge-1=0" && b.nodeUp(t) == "" })
	a.Close()
	eventually(t, func() bool { return b.nodeUp(t) == "edge-1=0" }) // b takes over at once
	if err := c.CoreV1().Nodes().Delete(context.Background(), "edge-1", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return b.nodeUp(t) == "" })
}

func TestChangedAutonomyRewritesItsEnd(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientset(node("edge-1"))
	w := stubWriter(t, c, roleUnheld, &ConditionWriter{})
	reconcile := func() {
		t.Helper()
		if _, err := w.reconcile(ctx, "edge-1"); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	n := autonomous("edge-1", "172800", edgeConnected(c, "edge-1"))
	if _, err := c.CoreV1().Nodes().Update(ctx, n, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	cond := edgeConnected(c, "edge-1")
	if end := cond.LastTransitionTime.Add(48 * time.Hour).UTC().Format(time.RFC3339); !strings.HasSuffix(cond.Message, end) {
		t.Fatalf("message %q, want end %s", cond.Message, end)
	}
}

// Every hub knows every edge that connected, whichever hub writes for it.
func TestClaimedEdgeKnownBeforeResync(t *testing.T) {
	p := newPKI(t)
	c := fake.NewClientset(node("edge-1"))
	a, b := condHub(t, p, "core-a", c), condHub(t, p, "core-b", c)
	mesh(a, b)
	nodeEdge(t, p, a, "edge-1")
	eventually(t, func() bool { return slices.Equal(b.cfg.Conditions.edges(), []string{"edge-1"}) })
}
