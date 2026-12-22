package hub

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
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
)

// role is what a hub is to a node.
type role int

const (
	roleNone   role = iota // nothing to write
	roleHolder             // it holds the tunnel: writes True
	roleUnheld             // no hub does, and it writes False for them all
)

// connState is what the ConditionWriter asks the hub.
type connState interface {
	role(node string) role
}

// ConditionWriter keeps EdgeConnected on edge Nodes. A node is reconciled
// Debounce after its last change, so a state that does not hold is never written,
// and again every Resync if wrong: a hub may be gone, or have been cut off.
type ConditionWriter struct {
	Client   kubernetes.Interface
	Debounce time.Duration // default 30 s
	Autonomy time.Duration // default 24 h
	Resync   time.Duration // default 10 min

	state  connState
	log    *slog.Logger
	cancel context.CancelFunc
	queue  workqueue.TypedRateLimitingInterface[string]
	mu     sync.Mutex
	due    map[string]time.Time // end of the debounce, by node
}

func (w *ConditionWriter) start(s connState, log *slog.Logger) {
	w.state, w.log = s, log
	w.Debounce = cmp.Or(w.Debounce, 30*time.Second)
	w.Autonomy = cmp.Or(w.Autonomy, 24*time.Hour)
	w.Resync = cmp.Or(w.Resync, 10*time.Minute)
	w.due = map[string]time.Time{}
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
		// Not at once: after a restart the edges need time to come back.
		select {
		case <-ctx.Done():
		case <-time.After(w.Resync):
			wait.UntilWithContext(ctx, w.resync, w.Resync)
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

// resync queues this hub's nodes whose condition is wrong or will expire.
// Nodes are read in pages: all of them at once would not fit the memory budget.
func (w *ConditionWriter) resync(ctx context.Context) {
	err := pager.New(pager.SimplePageFunc(func(o metav1.ListOptions) (runtime.Object, error) {
		return w.Client.CoreV1().Nodes().List(ctx, o)
	})).EachListItem(ctx, metav1.ListOptions{}, func(o runtime.Object) error {
		n := o.(*corev1.Node)
		cur := edgeCondition(n)
		switch w.state.role(n.Name) {
		case roleHolder:
			if cur.Status != corev1.ConditionTrue {
				w.queue.Add(n.Name)
			}
		case roleUnheld:
			if cur.Status != "" && cur.Reason != ReasonAutonomyExpired {
				w.queue.Add(n.Name)
			}
		}
		return nil
	})
	if err != nil {
		w.log.Warn("EdgeConnected resync", "err", err)
	}
}

// edgeCondition returns n's EdgeConnected, zero if it has none.
func edgeCondition(n *corev1.Node) corev1.NodeCondition {
	for _, c := range n.Status.Conditions {
		if c.Type == ConditionEdgeConnected {
			return c
		}
	}
	return corev1.NodeCondition{}
}

// reconcile writes node's condition if it is wrong, and returns after how long
// it will be so again, if known.
func (w *ConditionWriter) reconcile(ctx context.Context, node string) (again time.Duration, err error) {
	role := w.state.role(node)
	if role == roleNone {
		return 0, nil
	}
	n, err := w.Client.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	now := metav1.Now()
	cur := edgeCondition(n)
	c := corev1.NodeCondition{Type: ConditionEdgeConnected, LastHeartbeatTime: now, LastTransitionTime: now,
		Status: corev1.ConditionTrue, Reason: ReasonTunnelUp, Message: "The tunnel to 2k8s-hub is up"}
	if role == roleUnheld {
		c.Status, c.Reason, c.Message = corev1.ConditionFalse, ReasonAutonomyExpired, "The tunnel is down; autonomy expired"
		if cur.Status == c.Status {
			c.LastTransitionTime = cur.LastTransitionTime
		}
		expiry := c.LastTransitionTime.Add(w.Autonomy)
		if left := time.Until(expiry); left > 0 {
			c.Reason = ReasonAutonomous
			c.Message = fmt.Sprintf("The tunnel is down; autonomy left %s, until %s",
				left.Round(time.Second), expiry.UTC().Format(time.RFC3339))
			again = left + time.Second
		}
	}
	if cur.Status == c.Status && cur.Reason == c.Reason {
		return again, nil
	}
	b, err := json.Marshal(map[string]any{"status": map[string]any{"conditions": []corev1.NodeCondition{c}}})
	if err != nil {
		return 0, err
	}
	_, err = w.Client.CoreV1().Nodes().Patch(ctx, node, types.StrategicMergePatchType, b, metav1.PatchOptions{}, "status")
	if apierrors.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	w.log.Info("EdgeConnected written", "node", node, "status", c.Status, "reason", c.Reason)
	return again, nil
}
