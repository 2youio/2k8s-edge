package hub

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const debounce = 60 * time.Millisecond

func node(name string, conds ...corev1.NodeCondition) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{Conditions: conds}}
}

func edgeConnected(c *fake.Clientset, name string) *corev1.NodeCondition {
	n, err := c.CoreV1().Nodes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	for i := range n.Status.Conditions {
		if n.Status.Conditions[i].Type == ConditionEdgeConnected {
			return &n.Status.Conditions[i]
		}
	}
	return nil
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

// onlyNodeReadsAndStatusPatches fails if the hub wrote anything but Node status.
func onlyNodeReadsAndStatusPatches(t *testing.T, c *fake.Clientset) {
	t.Helper()
	for _, a := range c.Actions() {
		switch {
		case a.GetVerb() == "get" && a.GetResource().Resource == "nodes":
		case a.GetVerb() == "patch" && a.GetResource().Resource == "nodes" && a.GetSubresource() == "status":
		default:
			t.Errorf("unexpected API call %s %s/%s", a.GetVerb(), a.GetResource().Resource, a.GetSubresource())
		}
	}
}

func condHub(t *testing.T, p *pki, name string, c *fake.Clientset, autonomy time.Duration) *testHub {
	return startHub(t, p, name, hubOpts{client: c, cond: &ConditionWriter{Client: c, Debounce: debounce, Autonomy: autonomy, Logger: quiet}})
}

func TestEdgeConnectedWrittenAfterDebounce(t *testing.T) {
	p := newPKI(t)
	c := fake.NewClientset(node("edge-1"))
	a := condHub(t, p, "core-a", c, time.Hour)
	nodeEdge(t, p, a, "edge-1")
	if patches(c) != 0 {
		t.Fatal("written before the debounce")
	}
	eventually(t, func() bool {
		cond := edgeConnected(c, "edge-1")
		return cond != nil && cond.Status == corev1.ConditionTrue && cond.Reason == ReasonTunnelUp
	})
	time.Sleep(3 * debounce)
	if patches(c) != 1 {
		t.Fatalf("patches %d", patches(c))
	}
	onlyNodeReadsAndStatusPatches(t, c)
}

func TestShortOutageNotWritten(t *testing.T) {
	p := newPKI(t)
	c := fake.NewClientset(node("edge-1", corev1.NodeCondition{Type: ConditionEdgeConnected, Status: corev1.ConditionTrue}))
	a := condHub(t, p, "core-a", c, time.Hour)
	s := nodeEdge(t, p, a, "edge-1")
	s.Close()
	eventually(t, func() bool { return !a.held("edge-1") })
	nodeEdge(t, p, a, "edge-1")
	time.Sleep(4 * debounce)
	if patches(c) != 0 {
		t.Fatalf("short outage written: %d patches", patches(c))
	}
}

func TestTunnelLostThenAutonomyExpires(t *testing.T) {
	p := newPKI(t)
	c := fake.NewClientset(node("edge-1"))
	a := condHub(t, p, "core-a", c, 500*time.Millisecond)
	s := nodeEdge(t, p, a, "edge-1")
	eventually(t, func() bool {
		cond := edgeConnected(c, "edge-1")
		return cond != nil && cond.Status == corev1.ConditionTrue
	})
	s.Close()
	var lost metav1.Time
	eventually(t, func() bool {
		cond := edgeConnected(c, "edge-1")
		if cond == nil || cond.Reason != ReasonAutonomous {
			return false
		}
		lost = cond.LastTransitionTime
		return cond.Status == corev1.ConditionFalse && strings.Contains(cond.Message, "autonomy left")
	})
	eventually(t, func() bool { cond := edgeConnected(c, "edge-1"); return cond.Reason == ReasonAutonomyExpired })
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
	a, b := condHub(t, p, "core-a", c, time.Hour), condHub(t, p, "core-b", c, time.Hour)
	mesh(a, b)
	nodeEdge(t, p, a, "edge-1")
	eventually(t, func() bool {
		cond := edgeConnected(c, "edge-1")
		return cond != nil && cond.Status == corev1.ConditionTrue
	})
	eventually(t, holderIs(b, "edge-1", "core-a"))
	a.Close() // a restarts; the edge is back on b within the debounce
	nodeEdge(t, p, b, "edge-1")
	time.Sleep(4 * debounce)
	if patches(c) != 1 {
		t.Fatalf("restart rewrote EdgeConnected: %d patches", patches(c))
	}
	onlyNodeReadsAndStatusPatches(t, c)
}

func TestHubGoneUnheldWrittenByResponsible(t *testing.T) {
	p := newPKI(t)
	c := fake.NewClientset(node("edge-1"))
	a, b := condHub(t, p, "core-a", c, time.Hour), condHub(t, p, "core-b", c, time.Hour)
	mesh(a, b)
	nodeEdge(t, p, a, "edge-1")
	eventually(t, holderIs(b, "edge-1", "core-a"))
	a.Close() // the edge does not come back: b, now the lowest live hub, writes False
	eventually(t, func() bool {
		cond := edgeConnected(c, "edge-1")
		return cond != nil && cond.Status == corev1.ConditionFalse
	})
	if testutilCount(b, "edge-1") != 1 || metric(b.m.NodeTunnelUp.WithLabelValues("edge-1")) != 0 {
		t.Fatal("responsible hub does not report the node down")
	}
}

type stubState struct{ local, remote, resp bool }

func (s stubState) holdsLocal(string) bool { return s.local }
func (s stubState) held(string) bool       { return s.remote || s.local }
func (s stubState) responsible() bool      { return s.resp }
func (s stubState) reportUnheld(string)    {}

func stubWriter(c *fake.Clientset, s stubState, autonomy time.Duration) *ConditionWriter {
	w := &ConditionWriter{Client: c, Autonomy: autonomy, Logger: quiet}
	w.start(s)
	return w
}

func TestReconcileSkips(t *testing.T) {
	ctx := context.Background()
	for name, s := range map[string]stubState{"held elsewhere": {remote: true, resp: true}, "not responsible": {}} {
		c := fake.NewClientset(node("edge-1"))
		if err := stubWriter(c, s, time.Hour).reconcile(ctx, "edge-1"); err != nil || len(c.Actions()) != 0 {
			t.Errorf("%s: %v, %d calls", name, err, len(c.Actions()))
		}
	}
	c := fake.NewClientset()
	if err := stubWriter(c, stubState{local: true}, time.Hour).reconcile(ctx, "gone"); err != nil || patches(c) != 0 {
		t.Errorf("missing node: %v", err)
	}
}

func TestReconcileGetError(t *testing.T) {
	c := fake.NewClientset()
	c.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("boom")
	})
	if err := stubWriter(c, stubState{local: true}, time.Hour).reconcile(context.Background(), "edge-1"); err == nil {
		t.Fatal("error swallowed")
	}
}

func TestReconcileExpiredOutage(t *testing.T) {
	old := metav1.NewTime(time.Now().Add(-48 * time.Hour).Truncate(time.Second))
	c := fake.NewClientset(node("edge-1", corev1.NodeCondition{Type: ConditionEdgeConnected,
		Status: corev1.ConditionFalse, Reason: ReasonAutonomous, LastTransitionTime: old}))
	w := stubWriter(c, stubState{resp: true}, 24*time.Hour)
	if err := w.reconcile(context.Background(), "edge-1"); err != nil {
		t.Fatal(err)
	}
	cond := edgeConnected(c, "edge-1")
	if cond.Reason != ReasonAutonomyExpired || !cond.LastTransitionTime.Equal(&old) {
		t.Fatalf("%+v", cond)
	}
	// Already expired: nothing more to write.
	if err := w.reconcile(context.Background(), "edge-1"); err != nil || patches(c) != 1 {
		t.Fatalf("rewritten: %v, %d", err, patches(c))
	}
}

func TestReconcileAutonomousNotRewritten(t *testing.T) {
	c := fake.NewClientset(node("edge-1", corev1.NodeCondition{Type: ConditionEdgeConnected,
		Status: corev1.ConditionFalse, Reason: ReasonAutonomous, LastTransitionTime: metav1.Now()}))
	w := stubWriter(c, stubState{resp: true}, time.Hour)
	defer w.stop()
	if err := w.reconcile(context.Background(), "edge-1"); err != nil || patches(c) != 0 {
		t.Fatalf("rewritten: %v, %d", err, patches(c))
	}
	w.mu.Lock()
	pending := w.timers["edge-1"] != nil
	w.mu.Unlock()
	if !pending {
		t.Fatal("expiry not scheduled")
	}
}

func TestConditionWriterStop(t *testing.T) {
	c := fake.NewClientset(node("edge-1"))
	w := &ConditionWriter{Client: c, Debounce: time.Millisecond, Logger: quiet}
	w.start(stubState{local: true})
	if w.Autonomy != 24*time.Hour {
		t.Fatalf("default autonomy %v", w.Autonomy)
	}
	w.changed("edge-1")
	w.stop()
	w.changed("edge-1")
	time.Sleep(20 * time.Millisecond)
	if patches(c) != 0 {
		t.Fatal("written after stop")
	}
}

func TestConditionWriterDebounceResets(t *testing.T) {
	c := fake.NewClientset(node("edge-1"))
	var mu sync.Mutex
	gets := 0
	c.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		gets++
		mu.Unlock()
		return false, nil, nil
	})
	w := &ConditionWriter{Client: c, Debounce: 40 * time.Millisecond, Logger: quiet}
	w.start(stubState{local: true})
	defer w.stop()
	for range 5 {
		w.changed("edge-1")
		time.Sleep(10 * time.Millisecond)
	}
	eventually(t, func() bool { return patches(c) == 1 })
	mu.Lock()
	defer mu.Unlock()
	if gets != 1 {
		t.Fatalf("reconciled %d times for one settled change", gets)
	}
}
