// Package clustercheck looks whether the cluster gives 2k8s-edge what it needs, and says what is
// missing where kubectl shows it: in conditions and events of the hub's own Pod.
package clustercheck

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"

	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// Result is what a check found.
type Result struct {
	// Status is Unknown while nothing can be said yet.
	Status corev1.ConditionStatus
	// Reason is one word in CamelCase; Message says what does not work and what to do.
	Reason, Message string
}

func ok(message string) Result { return Result{corev1.ConditionTrue, "OK", message} }

func unknown(reason, message string) Result { return Result{corev1.ConditionUnknown, reason, message} }

func missing(reason, format string, a ...any) Result {
	return Result{corev1.ConditionFalse, reason, fmt.Sprintf(format, a...)}
}

// Check is one thing to look at.
type Check struct {
	// Type is the condition's.
	Type corev1.PodConditionType
	Run  func(ctx context.Context) Result
	// Holds is how long it need not be looked at again once it is True.
	Holds time.Duration
}

const (
	interval     = time.Minute
	remind       = 30 * time.Minute // between two events about the same; they live for an hour
	checkTimeout = 20 * time.Second
)

// Reporter runs the checks and writes what they find.
type Reporter struct {
	Client kubernetes.Interface
	// Namespace and Pod are the hub's own Pod.
	Namespace, Pod string
	Checks         []Check
	Registerer     prometheus.Registerer
	Logger         *slog.Logger

	uid   types.UID // the Pod's, by which kubectl finds its events; known once a condition is written
	gauge *prometheus.GaugeVec
	last  map[corev1.PodConditionType]told
}

type told struct {
	Result
	at, event time.Time
	written   bool // in the Pod's status
}

// Run checks until ctx ends.
func (r *Reporter) Run(ctx context.Context) {
	r.last = map[corev1.PodConditionType]told{}
	r.gauge = promauto.With(r.Registerer).NewGaugeVec(prometheus.GaugeOpts{Name: "edge_hub_cluster_check",
		Help: "What the cluster gives 2k8s-edge: 1 it is there, 0 it is missing, -1 not known yet."}, []string{"check"})
	wait.JitterUntilWithContext(ctx, r.round, interval, 0.2, true)
}

func (r *Reporter) round(ctx context.Context) {
	for _, c := range r.Checks {
		if t := r.last[c.Type]; t.written && t.Status == corev1.ConditionTrue && time.Since(t.at) < c.Holds {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, checkTimeout)
		res := c.Run(cctx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		r.last[c.Type] = r.tell(ctx, c.Type, r.last[c.Type], res)
	}
}

// tell writes what is new of res since t, and returns what has been told now.
func (r *Reporter) tell(ctx context.Context, typ corev1.PodConditionType, t told, res Result) told {
	if t.Status != res.Status || t.Reason != res.Reason {
		t.event = time.Time{}
		level := slog.LevelInfo
		if res.Status == corev1.ConditionFalse {
			level = slog.LevelWarn
		}
		r.Logger.Log(ctx, level, "cluster check", "check", typ, "status", res.Status, "reason", res.Reason, "message", res.Message)
	}
	t.written = t.written && t.Result == res
	t.Result, t.at = res, time.Now()
	r.gauge.WithLabelValues(string(typ)).Set(map[corev1.ConditionStatus]float64{corev1.ConditionTrue: 1, corev1.ConditionUnknown: -1}[res.Status])
	if !t.written {
		if err := r.writeCondition(ctx, typ, res); err != nil {
			r.Logger.Warn("cluster check not written, will retry", "check", typ, "err", err)
		} else {
			t.written = true
		}
	}
	if t.written && res.Status == corev1.ConditionFalse && time.Since(t.event) > remind {
		if err := r.writeEvent(ctx, res); err != nil {
			r.Logger.Warn("event not written, will retry", "check", typ, "err", err)
		} else {
			t.event = time.Now()
		}
	}
	return t
}

func (r *Reporter) writeCondition(ctx context.Context, typ corev1.PodConditionType, res Result) error {
	patch := nodes.Encode(map[string]any{"status": map[string]any{"conditions": []corev1.PodCondition{{
		Type: typ, Status: res.Status, Reason: res.Reason, Message: res.Message, LastTransitionTime: metav1.Now()}}}})
	pod, err := r.Client.CoreV1().Pods(r.Namespace).Patch(ctx, r.Pod, types.StrategicMergePatchType, []byte(patch), metav1.PatchOptions{}, "status")
	if err != nil {
		return err
	}
	r.uid = pod.UID
	return nil
}

func (r *Reporter) writeEvent(ctx context.Context, res Result) error {
	now := metav1.Now()
	_, err := r.Client.CoreV1().Events(r.Namespace).Create(ctx, &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Namespace: r.Namespace, GenerateName: r.Pod + "."},
		InvolvedObject: corev1.ObjectReference{APIVersion: "v1", Kind: "Pod", Namespace: r.Namespace, Name: r.Pod, UID: r.uid},
		Type:           corev1.EventTypeWarning, Reason: res.Reason, Message: res.Message,
		Source:         corev1.EventSource{Component: "2k8s-hub"},
		FirstTimestamp: now, LastTimestamp: now, Count: 1,
	}, metav1.CreateOptions{})
	return err
}
