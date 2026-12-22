package upgrade

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// SetupWithManager registers the controller. Nodes wake the upgrade that holds them
// when the agent reports, so a node's end is seen before the next poll.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("edgenodeupgrade").
		For(&edgev1.EdgeNodeUpgrade{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(holder),
			builder.WithPredicates(predicate.Funcs{UpdateFunc: agentReported})).
		// After errors too the timeouts are to be looked at in time; the default ends at 16 minutes.
		WithOptions(controller.Options{RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](100*time.Millisecond, 30*time.Second)}).
		Complete(r)
}

// holder maps a node to the upgrade recorded on it.
func holder(_ context.Context, o client.Object) []reconcile.Request {
	rec := readRecord(o.(*corev1.Node))
	if rec.Upgrade == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: rec.Upgrade}}}
}

// agentReported passes node updates that change what the agent reports or Ready.
func agentReported(e event.UpdateEvent) bool {
	o, n := e.ObjectOld.(*corev1.Node), e.ObjectNew.(*corev1.Node)
	for _, k := range []string{edgev1.AnnotationVersion, edgev1.AnnotationFailedTarget} {
		if o.Annotations[k] != n.Annotations[k] {
			return true
		}
	}
	return nodes.IsReady(o) != nodes.IsReady(n)
}
