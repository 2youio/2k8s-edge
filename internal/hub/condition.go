package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// EdgeConnected condition (D13).
const (
	ConditionEdgeConnected corev1.NodeConditionType = "EdgeConnected"
	ReasonTunnelUp                                  = "TunnelUp"
	ReasonAutonomous                                = "Autonomous"
	ReasonAutonomyExpired                           = "AutonomyExpired"
)

// connState is what the ConditionWriter asks the hub.
type connState interface {
	holdsLocal(node string) bool
	held(node string) bool
	responsible() bool
	reportUnheld(node string)
}

// ConditionWriter keeps EdgeConnected on edge Nodes. A node is reconciled
// Debounce after its last change, so a state that does not hold is never written.
// The holder writes True; the lowest-named live hub writes False for unheld nodes.
type ConditionWriter struct {
	Client   kubernetes.Interface
	Debounce time.Duration // default 30 s
	Autonomy time.Duration // default 24 h
	Logger   *slog.Logger

	state   connState
	log     *slog.Logger
	mu      sync.Mutex
	timers  map[string]*time.Timer
	stopped bool
}

func (w *ConditionWriter) start(s connState) {
	w.state = s
	w.timers = map[string]*time.Timer{}
	if w.Debounce <= 0 {
		w.Debounce = 30 * time.Second
	}
	if w.Autonomy <= 0 {
		w.Autonomy = 24 * time.Hour
	}
	w.log = w.Logger
	if w.log == nil {
		w.log = slog.Default()
	}
}

func (w *ConditionWriter) changed(node string) { w.schedule(node, w.Debounce) }

// schedule (re)sets node's single timer to reconcile it after d.
func (w *ConditionWriter) schedule(node string, d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return
	}
	if t := w.timers[node]; t != nil {
		t.Stop()
	}
	var t *time.Timer
	t = time.AfterFunc(d, func() {
		w.mu.Lock()
		if w.timers[node] != t {
			w.mu.Unlock()
			return
		}
		delete(w.timers, node)
		w.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := w.reconcile(ctx, node); err != nil {
			w.log.Warn("EdgeConnected not written", "node", node, "err", err)
		}
	})
	w.timers[node] = t
}

func (w *ConditionWriter) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	for _, t := range w.timers {
		t.Stop()
	}
	clear(w.timers)
}

func (w *ConditionWriter) reconcile(ctx context.Context, node string) error {
	up := w.state.holdsLocal(node)
	if !up && (w.state.held(node) || !w.state.responsible()) {
		return nil
	}
	if !up {
		w.state.reportUnheld(node)
	}
	n, err := w.Client.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var cur *corev1.NodeCondition
	for i := range n.Status.Conditions {
		if n.Status.Conditions[i].Type == ConditionEdgeConnected {
			cur = &n.Status.Conditions[i]
		}
	}
	now := metav1.Now()
	c := corev1.NodeCondition{Type: ConditionEdgeConnected, LastHeartbeatTime: now, LastTransitionTime: now}
	if up {
		if cur != nil && cur.Status == corev1.ConditionTrue {
			return nil
		}
		c.Status, c.Reason, c.Message = corev1.ConditionTrue, ReasonTunnelUp, "The tunnel to 2k8s-hub is up"
		return w.patch(ctx, node, c)
	}
	c.Status = corev1.ConditionFalse
	if cur != nil && cur.Status == corev1.ConditionFalse {
		c.LastTransitionTime = cur.LastTransitionTime
	}
	expiry := c.LastTransitionTime.Add(w.Autonomy)
	left := time.Until(expiry)
	if left > 0 {
		c.Reason = ReasonAutonomous
		c.Message = fmt.Sprintf("The tunnel is down; autonomy left %s, until %s",
			left.Round(time.Second), expiry.UTC().Format(time.RFC3339))
		w.schedule(node, left+time.Second)
	} else {
		c.Reason, c.Message = ReasonAutonomyExpired, "The tunnel is down; autonomy expired"
	}
	if cur != nil && cur.Status == c.Status && cur.Reason == c.Reason {
		return nil
	}
	return w.patch(ctx, node, c)
}

func (w *ConditionWriter) patch(ctx context.Context, node string, c corev1.NodeCondition) error {
	b, err := json.Marshal(map[string]any{"status": map[string]any{"conditions": []corev1.NodeCondition{c}}})
	if err != nil {
		return err
	}
	_, err = w.Client.CoreV1().Nodes().Patch(ctx, node, types.StrategicMergePatchType, b, metav1.PatchOptions{}, "status")
	if err == nil {
		w.log.Info("EdgeConnected written", "node", node, "status", c.Status, "reason", c.Reason)
	}
	return err
}
