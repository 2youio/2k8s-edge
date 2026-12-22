// Package autonomy keeps the pods of an edge node that has lost its tunnel from being evicted:
// it makes them tolerate the taints of a lost node for as long as the node's autonomy.
package autonomy

import (
	"context"
	"errors"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/pager"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

const workers = 8

// bound selects the pods that have a node.
var bound = fields.OneTermNotEqualSelector("spec.nodeName", "").String()

// Reconciler lengthens the tolerations of pods bound to 2k8s-edge nodes. It holds no pods, of
// which a cluster has too many: each is looked at as it passes by in the list or the watch.
type Reconciler struct {
	// Nodes reads Nodes and Sites from a cache.
	Nodes client.Reader
	// Pods should have a rate limit of its own: a first start patches every edge pod.
	Pods kubernetes.Interface
	// MinBackoff and MaxBackoff bound the delay of another list or watch.
	MinBackoff, MaxBackoff time.Duration

	// queued holds what a patch needs of the pods in the queue, by types.NamespacedName.
	queued sync.Map
}

type queue = workqueue.TypedRateLimitingInterface[ctrl.Request]

// SetupWithManager registers the controller. A request names a pod, or without a namespace a
// node, all of whose pods are looked at: it is new, or its autonomy has changed.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("edge-autonomy").
		Watches(&corev1.Node{}, &handler.EnqueueRequestForObject{}, builder.WithPredicates(predicate.Funcs{
			// The list of all pods covers the nodes that are there at the start.
			CreateFunc: func(e event.CreateEvent) bool { return !e.IsInInitialList },
			UpdateFunc: autonomyChanged,
			DeleteFunc: func(event.DeleteEvent) bool { return false },
		})).
		WatchesRawSource(source.Func(func(ctx context.Context, q queue) error {
			go r.watchPods(ctx, q)
			return nil
		})).
		WithOptions(controller.Options{MaxConcurrentReconciles: workers}).
		Complete(r)
}

func autonomyChanged(e event.UpdateEvent) bool {
	o, n := e.ObjectOld.(*corev1.Node), e.ObjectNew.(*corev1.Node)
	return nodes.IsEdge(o) != nodes.IsEdge(n) || !ptr.Equal(nodes.AutonomySeconds(o), nodes.AutonomySeconds(n))
}

// Reconcile implements reconcile.Reconciler.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Namespace == "" {
		return ctrl.Result{}, r.fixNode(ctx, req.Name)
	}
	if p, ok := r.queued.LoadAndDelete(req.NamespacedName); ok {
		return ctrl.Result{}, r.fix(ctx, p.(*corev1.Pod))
	}
	p, err := r.Pods.CoreV1().Pods(req.Namespace).Get(ctx, req.Name, metav1.GetOptions{}) // after an error
	if err == nil {
		err = r.fix(ctx, p)
	}
	return ctrl.Result{}, client.IgnoreNotFound(err)
}

func (r *Reconciler) fixNode(ctx context.Context, name string) error {
	if _, edge, err := r.autonomy(ctx, name); err != nil || !edge {
		return err
	}
	// From the apiserver's cache, which has an index of this. A pod it lacks is yet to come by
	// in the watch.
	pods, err := r.Pods.CoreV1().Pods("").List(ctx, metav1.ListOptions{ResourceVersion: "0",
		FieldSelector: fields.OneTermEqualSelector("spec.nodeName", name).String()})
	if err != nil {
		return err
	}
	var errs []error
	for i := range pods.Items {
		errs = append(errs, r.fix(ctx, &pods.Items[i]))
	}
	return errors.Join(errs...)
}

// autonomy returns a node's, nil without a limit; edge is false if it is not, or no longer, a
// 2k8s-edge node.
func (r *Reconciler) autonomy(ctx context.Context, node string) (seconds *int64, edge bool, err error) {
	var n corev1.Node
	if err := r.Nodes.Get(ctx, client.ObjectKey{Name: node}, &n, client.UnsafeDisableDeepCopy); err != nil {
		return nil, false, client.IgnoreNotFound(err)
	}
	site := n.Labels[edgev1.LabelSite]
	if seconds = nodes.AutonomySeconds(&n); seconds != nil || site == "" || !nodes.IsEdge(&n) {
		return seconds, nodes.IsEdge(&n), nil
	}
	// The Site's limit may not have been copied yet, and what is given is never taken back.
	var s edgev1.Site
	if err := r.Nodes.Get(ctx, client.ObjectKey{Name: site}, &s, client.UnsafeDisableDeepCopy); client.IgnoreNotFound(err) != nil {
		return nil, false, err
	}
	if v := s.Spec.AutonomySeconds; v != nil {
		seconds = nodes.Autonomy(*v)
	}
	return seconds, true, nil
}

// wanted returns the tolerations a pod should have, nil if it has them.
func (r *Reconciler) wanted(ctx context.Context, p *corev1.Pod) ([]corev1.Toleration, error) {
	if p.Spec.NodeName == "" || exempt(p) {
		return nil, nil
	}
	seconds, edge, err := r.autonomy(ctx, p.Spec.NodeName)
	if err != nil || !edge {
		return nil, err
	}
	return lengthen(p.Spec.Tolerations, seconds), nil
}

// fix patches a pod that needs it.
func (r *Reconciler) fix(ctx context.Context, p *corev1.Pod) error {
	pods := r.Pods.CoreV1().Pods(p.Namespace)
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		ts, err := r.wanted(ctx, p)
		if err != nil || ts == nil {
			return err
		}
		// The patch replaces the whole list, so it must not be made from an old one.
		patch := nodes.Encode(map[string]any{
			"metadata": map[string]any{"uid": p.UID, "resourceVersion": p.ResourceVersion},
			"spec":     map[string]any{"tolerations": ts},
		})
		_, err = pods.Patch(ctx, p.Name, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
		if apierrors.IsConflict(err) {
			now, gerr := pods.Get(ctx, p.Name, metav1.GetOptions{})
			if gerr != nil {
				return gerr
			}
			p = now
		}
		return err
	})
	return client.IgnoreNotFound(err)
}

// watchPods queues each pod that needs a patch, until ctx ends.
func (r *Reconciler) watchPods(ctx context.Context, q queue) {
	backoff := tunnel.Backoff{Min: r.MinBackoff, Max: r.MaxBackoff}
	tunnel.Retry(ctx, backoff, func(ctx context.Context, up func()) error {
		rv, err := r.listPods(ctx, func(p *corev1.Pod) error { return r.check(ctx, p, q, handler.LowPriority) })
		if err != nil {
			return err
		}
		up()
		return r.follow(ctx, rv, func(p *corev1.Pod) error { return r.check(ctx, p, q, 0) })
	}, func(err error, d time.Duration) {
		log.FromContext(ctx).Info("Listing the pods again", "reason", err.Error(), "retryIn", d)
	})
}

// check queues a pod if it needs a patch. New pods must not wait for all those of a first start.
func (r *Reconciler) check(ctx context.Context, p *corev1.Pod, q queue, priority int) error {
	ts, err := r.wanted(ctx, p)
	if err != nil || ts == nil {
		return err
	}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(p)}
	r.queued.Store(req.NamespacedName, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace, Name: p.Name, UID: p.UID, ResourceVersion: p.ResourceVersion},
		Spec:       corev1.PodSpec{NodeName: p.Spec.NodeName, Tolerations: p.Spec.Tolerations},
	})
	if pq, ok := q.(priorityqueue.PriorityQueue[ctrl.Request]); ok {
		pq.AddWithOpts(priorityqueue.AddOpts{Priority: &priority}, req)
	} else {
		q.Add(req)
	}
	return nil
}

// listPods calls f for each pod that has a node, and returns the list's resourceVersion.
func (r *Reconciler) listPods(ctx context.Context, f func(*corev1.Pod) error) (rv string, err error) {
	p := pager.New(func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
		page, err := r.Pods.CoreV1().Pods("").List(ctx, o)
		if err == nil && rv == "" { // of the first: what changes from then on is in the watch
			rv = page.ResourceVersion
		}
		return page, err
	})
	p.PageBufferSize = 0 // read no pages ahead
	err = p.EachListItem(ctx, metav1.ListOptions{FieldSelector: bound}, func(o runtime.Object) error { return f(o.(*corev1.Pod)) })
	return rv, err
}

// follow calls f for each pod that changes after rv, until ctx ends or changes are lost.
func (r *Reconciler) follow(ctx context.Context, rv string, f func(*corev1.Pod) error) error {
	backoff := tunnel.Backoff{Min: r.MinBackoff, Max: r.MaxBackoff}
	for {
		w, err := r.Pods.CoreV1().Pods("").Watch(ctx, metav1.ListOptions{FieldSelector: bound, ResourceVersion: rv, AllowWatchBookmarks: true})
		if err == nil {
			if rv, err = read(w, rv, f); err == nil {
				backoff.Reset()
			}
		}
		if apierrors.IsResourceExpired(err) || apierrors.IsGone(err) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		delay := backoff.Next()
		if err != nil {
			log.FromContext(ctx).Info("Watching the pods again", "reason", err.Error(), "retryIn", delay)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay): // the apiserver ends each watch after a while
		}
	}
}

// read calls f for the pods of a watch until it ends, and returns the last resourceVersion.
func read(w watch.Interface, rv string, f func(*corev1.Pod) error) (string, error) {
	defer w.Stop()
	for ev := range w.ResultChan() {
		p, ok := ev.Object.(*corev1.Pod)
		if !ok {
			return rv, apierrors.FromObject(ev.Object)
		}
		if ev.Type == watch.Added || ev.Type == watch.Modified {
			if err := f(p); err != nil {
				return rv, err
			}
		}
		rv = p.ResourceVersion
	}
	return rv, nil
}
