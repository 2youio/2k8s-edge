// Package endpointzone has Kubernetes correct the zones of endpoints when a node changes its zone: it copies
// them from the node only when it processes the Service, which a new label does not make it do.
package endpointzone

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/flowcontrol"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

const (
	// settle is how long changes wait for others, to share one look.
	settle = 5 * time.Second
	// retry is the time to the second look, and doubles with each: Kubernetes may see a label later than the hub.
	retry = 10 * time.Second
	// giveUp is how long after the last change the hub goes on.
	giveUp = 10 * time.Minute

	pageSize = 500
	// managedBy is the value of discoveryv1.LabelManagedBy on the slices that a Service's update corrects.
	managedBy = "endpointslice-controller.k8s.io"
)

// Reconciler touches the Services whose endpoints have another zone than their 2k8s-edge nodes.
type Reconciler struct {
	// Client reads Nodes from the cache, and patches Services.
	Client client.Client
	// Slices reads EndpointSlices from the apiserver: a cache of them would be large, and seldom used.
	Slices   client.Reader
	Recorder events.EventRecorder
	// Limiter is for the patches: each may change a slice, which all edge nodes get.
	Limiter flowcontrol.RateLimiter
	Clock   clock.PassiveClock

	// changed says that a zone has changed since the last look began.
	changed atomic.Bool
	// since is when the first look after the last change succeeded, delay the time to the next one.
	since time.Time
	delay time.Duration
	// refused says that the log has the missing right.
	refused bool
}

// Reconcile looks at the whole cluster: there is only one request.
func (r *Reconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	if r.changed.Swap(false) {
		r.since, r.delay = time.Time{}, retry
	}
	wrong, err := r.look(ctx)
	if apierrors.IsForbidden(err) {
		return r.lacksRights(ctx, err)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if r.since.IsZero() {
		r.since = r.Clock.Now()
	}
	left := giveUp - r.Clock.Since(r.since)
	switch {
	case len(wrong) == 0 && r.delay > retry:
		return ctrl.Result{}, nil
	case len(wrong) == 0: // look once more: Kubernetes may still write what it knew before the change
	case left <= 0:
		r.report(ctx, wrong)
		return ctrl.Result{}, nil
	default:
		if err := r.touch(ctx, wrong); apierrors.IsForbidden(err) {
			return r.lacksRights(ctx, err)
		} else if err != nil {
			return ctrl.Result{}, err
		}
		r.refused = false
	}
	next := min(r.delay, left)
	r.delay *= 2
	return ctrl.Result{RequeueAfter: next}, nil
}

// lacksRights is for a hub with an older manifest, or one that comes before its new one. It logs that once.
func (r *Reconciler) lacksRights(ctx context.Context, err error) (ctrl.Result, error) {
	if !r.refused {
		log.FromContext(ctx).Error(err, "the zones of endpoints are not corrected: 2k8s-hub lacks the rights of deploy/hub/rbac.yaml, or a policy refuses its patches")
	}
	r.refused = true
	r.changed.Store(true)
	return ctrl.Result{RequeueAfter: giveUp}, nil
}

// look returns the Services with wrong zones, each with the nodes whose zones are wrong.
func (r *Reconciler) look(ctx context.Context) (services, error) {
	var edges corev1.NodeList
	if err := r.Client.List(ctx, &edges, nodes.EdgeSelector, client.UnsafeDisableDeepCopy); err != nil {
		return nil, err
	}
	zones := make(map[string]string, len(edges.Items))
	for i := range edges.Items {
		zones[edges.Items[i].Name] = edges.Items[i].Labels[corev1.LabelTopologyZone]
	}
	wrong := services{}
	for next := ""; ; {
		var page discoveryv1.EndpointSliceList
		if err := r.Slices.List(ctx, &page, client.MatchingLabels{discoveryv1.LabelManagedBy: managedBy}, client.Limit(pageSize), client.Continue(next)); err != nil {
			return nil, err
		}
		for i := range page.Items {
			s := &page.Items[i]
			svc := types.NamespacedName{Namespace: s.Namespace, Name: s.Labels[discoveryv1.LabelServiceName]}
			if svc.Name == "" {
				continue
			}
			for _, e := range s.Endpoints {
				node := ptr.Deref(e.NodeName, "")
				if zone, ok := zones[node]; ok && zone != ptr.Deref(e.Zone, "") {
					if wrong[svc] == nil {
						wrong[svc] = sets.New[string]()
					}
					wrong[svc].Insert(node)
				}
			}
		}
		if next = page.Continue; next == "" {
			return wrong, nil
		}
	}
}

// touch has Kubernetes process the Services. One that cannot be patched does not keep the others waiting; the
// error is Forbidden if none may be.
func (r *Reconciler) touch(ctx context.Context, wrong services) error {
	l := log.FromContext(ctx)
	l.Info("endpoints have other zones than their nodes: touching the Services", "services", len(wrong), "some", wrong.some())
	patch := nodes.Encode(map[string]any{"metadata": map[string]any{"annotations": map[string]string{
		edgev1.AnnotationZonesRefreshed: r.Clock.Now().UTC().Format(time.RFC3339Nano)}}})
	var failed []error
	forbidden := 0
	for svc := range wrong {
		if err := r.Limiter.Wait(ctx); err != nil {
			return err
		}
		o := &corev1.Service{}
		o.Namespace, o.Name = svc.Namespace, svc.Name
		if err := r.Client.Patch(ctx, o, client.RawPatch(types.MergePatchType, []byte(patch))); client.IgnoreNotFound(err) != nil {
			failed = append(failed, err)
			if apierrors.IsForbidden(err) {
				forbidden++
			}
		}
	}
	if forbidden == len(wrong) {
		return failed[0]
	}
	if len(failed) > 0 {
		l.Error(errors.Join(failed[:min(len(failed), 3)]...), "Services were not touched", "services", len(failed))
	}
	return nil
}

// report says on the nodes that the hub has stopped trying.
func (r *Reconciler) report(ctx context.Context, wrong services) {
	log.FromContext(ctx).Info("endpoints still have other zones than their nodes: no more tries until a zone changes", "services", len(wrong), "some", wrong.some())
	byNode := map[string][]string{}
	for svc, on := range wrong {
		for node := range on {
			byNode[node] = append(byNode[node], svc.String())
		}
	}
	for node, names := range byNode {
		var n corev1.Node
		if err := r.Client.Get(ctx, client.ObjectKey{Name: node}, &n); err != nil {
			continue // it is gone
		}
		r.Recorder.Eventf(&n, nil, corev1.EventTypeWarning, edgev1.ReasonEndpointZonesOutdated, "RefreshZones",
			"Endpoints on this node have another zone than the node, so other sites may see them, or its own may not: %s", nodes.Names(names))
	}
}

// services have wrong zones, each on these nodes.
type services map[types.NamespacedName]sets.Set[string]

// some names them for a message.
func (s services) some() string {
	var names []string
	for svc := range s {
		names = append(names, svc.String())
	}
	return nodes.Names(names)
}

type queue = workqueue.TypedRateLimitingInterface[reconcile.Request]

// wake asks for a look.
func (r *Reconciler) wake(q queue) {
	r.changed.Store(true)
	q.AddAfter(reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}, settle)
}

// handler wakes for 2k8s-edge nodes: for each at the start, as a zone may have changed while no hub led.
func (r *Reconciler) handler() handler.Funcs {
	return handler.Funcs{
		CreateFunc: func(_ context.Context, e event.CreateEvent, q queue) {
			if nodes.IsEdge(e.Object.(*corev1.Node)) {
				r.wake(q)
			}
		},
		UpdateFunc: func(_ context.Context, e event.UpdateEvent, q queue) {
			before, now := e.ObjectOld.(*corev1.Node), e.ObjectNew.(*corev1.Node)
			if nodes.IsEdge(now) && (!nodes.IsEdge(before) || before.Labels[corev1.LabelTopologyZone] != now.Labels[corev1.LabelTopologyZone]) {
				r.wake(q)
			}
		},
	}
}

// SetupWithManager registers the controller.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("edge-endpoint-zone").
		Watches(&corev1.Node{}, r.handler()).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1,
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](time.Second, time.Minute)}).
		Complete(r)
}
