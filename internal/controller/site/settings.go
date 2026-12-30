package site

import (
	"context"
	"maps"
	"slices"
	"strconv"

	corev1 "k8s.io/api/core/v1"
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

// SettingsReconciler copies a Site's autonomy and site-local onto its 2k8s-edge nodes as
// annotations, and gives them the zone of their site: see nodes.SetZone. Node labels of the same names
// override the settings: see nodes.AutonomySeconds.
type SettingsReconciler struct {
	Client client.Client
	// KubeEdge says that nodegroup.Reconciler runs, which sets the zones while there are KubeEdge nodes.
	KubeEdge bool
}

// Reconcile implements reconcile.Reconciler for Nodes.
func (r *SettingsReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var n corev1.Node
	if err := r.Client.Get(ctx, req.NamespacedName, &n); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !nodes.IsEdge(&n) {
		return ctrl.Result{}, nil
	}
	var autonomy, siteLocal string
	if name := n.Labels[edgev1.LabelSite]; name != "" {
		var s edgev1.Site
		if err := r.Client.Get(ctx, client.ObjectKey{Name: name}, &s); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		if v := s.Spec.AutonomySeconds; v != nil {
			autonomy = strconv.FormatInt(*v, 10)
		}
		if v := s.Spec.SiteLocal; v != nil {
			siteLocal = strconv.FormatBool(*v)
		}
	}
	orig := n.DeepCopy()
	nodes.SetAnnotation(&n, edgev1.AnnotationAutonomySeconds, autonomy)
	nodes.SetAnnotation(&n, edgev1.AnnotationSiteLocal, siteLocal)
	others, err := r.othersSetZones(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !others {
		nodes.SetZone(&n)
	}
	if maps.Equal(orig.Annotations, n.Annotations) && maps.Equal(orig.Labels, n.Labels) {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, r.Client.Patch(ctx, &n, client.MergeFrom(orig))
}

func (r *SettingsReconciler) othersSetZones(ctx context.Context) (bool, error) {
	if !r.KubeEdge {
		return false, nil
	}
	var list corev1.NodeList // only read
	err := r.Client.List(ctx, &list, client.UnsafeDisableDeepCopy)
	return slices.ContainsFunc(list.Items, func(n corev1.Node) bool { return nodes.IsKubeEdge(&n) }), err
}

// SetupWithManager registers the controller; a Site wakes all its nodes, hence the
// concurrency.
func (r *SettingsReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("site-settings").
		For(&corev1.Node{}, builder.WithPredicates(predicate.Funcs{UpdateFunc: settingsChanged})).
		Watches(&edgev1.Site{}, handler.EnqueueRequestsFromMapFunc(r.nodesOf),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: 8}).
		Complete(r)
}

// settingsChanged passes node updates that change its site, its zone or the copied values.
func settingsChanged(e event.UpdateEvent) bool {
	o, n := e.ObjectOld, e.ObjectNew
	for _, k := range []string{edgev1.LabelSite, edgev1.LabelEdgeAgent, corev1.LabelTopologyZone} {
		if o.GetLabels()[k] != n.GetLabels()[k] {
			return true
		}
	}
	for _, k := range []string{edgev1.AnnotationAutonomySeconds, edgev1.AnnotationSiteLocal, edgev1.AnnotationZone} {
		if o.GetAnnotations()[k] != n.GetAnnotations()[k] {
			return true
		}
	}
	return false
}

func (r *SettingsReconciler) nodesOf(ctx context.Context, o client.Object) []reconcile.Request {
	var list corev1.NodeList
	if err := r.Client.List(ctx, &list, nodes.EdgeSelector, client.MatchingLabels{edgev1.LabelSite: o.GetName()},
		client.UnsafeDisableDeepCopy); err != nil {
		return nil
	}
	out := make([]reconcile.Request, len(list.Items))
	for i := range list.Items {
		out[i].Name = list.Items[i].Name
	}
	return out
}
