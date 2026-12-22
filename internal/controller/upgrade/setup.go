package upgrade

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// IndexPods registers the Pod index by node name the controller lists with.
func IndexPods(ctx context.Context, idx client.FieldIndexer) error {
	return idx.IndexField(ctx, &corev1.Pod{}, PodNodeNameIndex, PodNodeName)
}

// PodNodeName is the index function of PodNodeNameIndex.
func PodNodeName(o client.Object) []string {
	if n := o.(*corev1.Pod).Spec.NodeName; n != "" {
		return []string{n}
	}
	return nil
}

// SetupWithManager registers the controller. Nodes wake the upgrade that holds them
// when the agent reports, so a node's end is seen before the next poll.
func (r *Reconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	if err := IndexPods(ctx, mgr.GetFieldIndexer()); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("edgenodeupgrade").
		For(&edgev1.EdgeNodeUpgrade{}).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(holder),
			builder.WithPredicates(predicate.Funcs{UpdateFunc: agentReported})).
		Complete(r)
}

// holder maps a node to the upgrade recorded on it.
func holder(_ context.Context, o client.Object) []reconcile.Request {
	rec := readRecord(o.(*corev1.Node))
	if rec == nil {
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
