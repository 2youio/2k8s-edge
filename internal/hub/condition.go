package hub

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/pager"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"

	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// EdgeConnected condition (D13).
const (
	ConditionEdgeConnected corev1.NodeConditionType = "EdgeConnected"
	ReasonTunnelUp                                  = "TunnelUp"
	ReasonAutonomous                                = "Autonomous"
	ReasonAutonomyExpired                           = "AutonomyExpired"
)

const (
	conditionWorkers = 8
	conditionTimeout = 30 * time.Second
	maxAutonomy      = 100 * 365 * 24 * time.Hour // keeps Durations from overflowing
)

// role is what a hub is to a node.
type role int

const (
	roleNone   role = iota // nothing to write
	roleHolder             // it holds the tunnel: writes True
	roleUnheld             // no hub does, and it writes False for them all
)

// ConditionWriter keeps EdgeConnected on edge Nodes. A node is reconciled
// Debounce after its last change, so a state that does not hold is never written,
// and again every Resync if wrong: a hub may be gone, or have been cut off.
type ConditionWriter struct {
	Client   kubernetes.Interface
	Debounce time.Duration // default 30 s
	Resync   time.Duration // default 10 min

	role   func(node string) role // this hub's
	log    *slog.Logger
	cancel context.CancelFunc
	queue  workqueue.TypedRateLimitingInterface[string]
	mu     sync.Mutex
	due    map[string]time.Time // end of the debounce, by node
	seen   map[string]time.Time // when an edge's Node was last read, by node
}

func (w *ConditionWriter) start(role func(string) role, log *slog.Logger) {
	w.role, w.log = role, log
	w.Debounce = cmp.Or(w.Debounce, 30*time.Second)
	w.Resync = cmp.Or(w.Resync, 10*time.Minute)
	w.due, w.seen = map[string]time.Time{}, map[string]time.Time{}
	w.queue = workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	var ctx context.Context
	ctx, w.cancel = context.WithCancel(context.Background())
	for range conditionWorkers {
		go func() {
			for w.next(ctx) {
			}
		}()
	}
	go func() {
		// Nothing is written at first: after a restart the edges need time to come back.
		_ = wait.PollUntilContextCancel(ctx, 5*time.Second, true, func(ctx context.Context) (bool, error) {
			return w.resync(ctx, false) == nil, nil
		})
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(w.Resync):
				_ = w.resync(ctx, true)
			}
		}
	}()
}

func (w *ConditionWriter) stop() {
	w.cancel()
	w.queue.ShutDown()
}

// changed (re)starts node's debounce.
func (w *ConditionWriter) changed(node string) {
	w.mu.Lock()
	w.due[node] = time.Now().Add(w.Debounce)
	w.mu.Unlock()
	w.queue.AddAfter(node, w.Debounce)
}

// next reconciles one node; false once stopped.
func (w *ConditionWriter) next(ctx context.Context) bool {
	node, stopped := w.queue.Get()
	if stopped {
		return false
	}
	defer w.queue.Done(node)
	w.mu.Lock()
	left := time.Until(w.due[node])
	if left <= 0 {
		delete(w.due, node)
	}
	w.mu.Unlock()
	if left > 0 { // changed again since it was queued
		w.queue.AddAfter(node, left)
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, conditionTimeout)
	defer cancel()
	again, err := w.reconcile(ctx, node)
	if err != nil {
		w.log.Warn("EdgeConnected not written, will retry", "node", node, "err", err)
		w.queue.AddRateLimited(node)
		return true
	}
	w.queue.Forget(node)
	if again > 0 {
		w.queue.AddAfter(node, again)
	}
	return true
}

// resync notes which edges exist and, if write is set, queues those whose
// condition this hub writes and is wrong or will expire. Nodes are read in
// pages: all of them at once would not fit the memory budget.
func (w *ConditionWriter) resync(ctx context.Context, write bool) error {
	start := time.Now()
	err := pager.New(pager.SimplePageFunc(func(o metav1.ListOptions) (runtime.Object, error) {
		return w.Client.CoreV1().Nodes().List(ctx, o)
	})).EachListItem(ctx, metav1.ListOptions{}, func(o runtime.Object) error {
		n := o.(*corev1.Node)
		role, cur := w.role(n.Name), edgeCondition(n)
		if cur.Status != "" {
			w.sawEdge(n.Name)
		}
		if !write || role == roleNone || role == roleUnheld && cur.Status == "" { // no edge, or one never connected
			return nil
		}
		if c, again := wanted(n, role); !same(cur, c) {
			w.queue.Add(n.Name)
		} else if again > 0 {
			w.queue.AddAfter(n.Name, again)
		}
		return nil
	})
	if err != nil {
		w.log.Warn("EdgeConnected resync", "err", err)
		return err
	}
	w.mu.Lock()
	maps.DeleteFunc(w.seen, func(_ string, at time.Time) bool { return at.Before(start) })
	w.mu.Unlock()
	return nil
}

func (w *ConditionWriter) sawEdge(node string) {
	w.mu.Lock()
	w.seen[node] = time.Now()
	w.mu.Unlock()
}

// edges returns the Nodes known to have or have had a tunnel.
func (w *ConditionWriter) edges() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Collect(maps.Keys(w.seen))
}

// edgeCondition returns n's EdgeConnected, zero if it has none.
func edgeCondition(n *corev1.Node) corev1.NodeCondition {
	return ptr.Deref(nodes.Condition(n, ConditionEdgeConnected), corev1.NodeCondition{})
}

// same reports whether the conditions differ in nothing worth a write.
func same(a, b corev1.NodeCondition) bool { return a.Status == b.Status && a.Reason == b.Reason }

// wanted returns the condition n should have by this hub's role, and after how
// long that will change by itself, 0 if it will not.
func wanted(n *corev1.Node, role role) (c corev1.NodeCondition, again time.Duration) {
	now := metav1.Now()
	c = corev1.NodeCondition{Type: ConditionEdgeConnected, LastHeartbeatTime: now, LastTransitionTime: now,
		Status: corev1.ConditionTrue, Reason: ReasonTunnelUp, Message: "The tunnel to 2k8s-hub is up"}
	if role == roleHolder {
		return c, 0
	}
	c.Status, c.Reason, c.Message = corev1.ConditionFalse, ReasonAutonomyExpired, "The tunnel is down; autonomy expired"
	if cur := edgeCondition(n); cur.Status == c.Status {
		c.LastTransitionTime = cur.LastTransitionTime
	}
	autonomy := min(nodes.AutonomySeconds(n), int64(maxAutonomy/time.Second))
	expiry := c.LastTransitionTime.Add(time.Duration(autonomy) * time.Second)
	left := time.Until(expiry)
	if left <= 0 {
		return c, 0
	}
	c.Reason = ReasonAutonomous
	c.Message = fmt.Sprintf("The tunnel is down; autonomy left %s, until %s",
		left.Round(time.Second), expiry.UTC().Format(time.RFC3339))
	return c, left + time.Second
}

// reconcile writes node's condition if it is wrong, and returns after how long
// it will be so again, 0 if not known.
func (w *ConditionWriter) reconcile(ctx context.Context, node string) (again time.Duration, err error) {
	role := w.role(node)
	if role == roleNone {
		return 0, nil
	}
	n, err := w.Client.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
	if err != nil {
		return 0, w.gone(node, err)
	}
	w.sawEdge(node)
	c, again := wanted(n, role)
	if same(edgeCondition(n), c) {
		return again, nil
	}
	b, err := json.Marshal(map[string]any{"status": map[string]any{"conditions": []corev1.NodeCondition{c}}})
	if err != nil {
		return 0, err
	}
	_, err = w.Client.CoreV1().Nodes().Patch(ctx, node, types.StrategicMergePatchType, b, metav1.PatchOptions{}, "status")
	if err != nil {
		return 0, w.gone(node, err)
	}
	w.log.Info("EdgeConnected written", "node", node, "status", c.Status, "reason", c.Reason)
	return again, nil
}

// gone forgets node if err says that it does not exist, else returns err.
func (w *ConditionWriter) gone(node string, err error) error {
	if !apierrors.IsNotFound(err) {
		return err
	}
	w.mu.Lock()
	delete(w.seen, node)
	w.mu.Unlock()
	return nil
}
