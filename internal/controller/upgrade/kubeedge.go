package upgrade

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"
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

// CountName is the ConfigMap, in edgev1.Namespace, that says how many nodes still need KubeEdge.
const CountName = "kubeedge-nodes"

// maxCounted is how many nodes the ConfigMap names.
const maxCounted = 100

// CountReconciler keeps the ConfigMap CountName: once its count is 0, and noneSince as old as
// the reader wants, KubeEdge can go. "checked" tells a count that nobody keeps any more.
type CountReconciler struct {
	Client client.Client
	// Reader reads from the apiserver: a cache would hold all ConfigMaps.
	Reader client.Reader
	Clock  clock.PassiveClock
	// Period is how often "checked" is renewed.
	Period time.Duration
}

// Reconcile implements reconcile.Reconciler.
func (r *CountReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	var list corev1.NodeList // only read
	if err := r.Client.List(ctx, &list, client.UnsafeDisableDeepCopy); err != nil {
		return ctrl.Result{}, err
	}
	var names []string
	for i := range list.Items {
		if n := &list.Items[i]; needsKubeEdge(n, r.Clock.Now()) {
			names = append(names, n.Name)
		}
	}
	slices.Sort(names)
	now := r.Clock.Now().UTC().Format(time.RFC3339)
	data := map[string]string{"checked": now, "count": strconv.Itoa(len(names)), "nodes": strings.Join(names[:min(len(names), maxCounted)], "\n")}

	cm := corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: CountName, Namespace: edgev1.Namespace}}
	err := r.Reader.Get(ctx, client.ObjectKeyFromObject(&cm), &cm)
	if client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	if len(names) == 0 {
		if data["noneSince"] = cm.Data["noneSince"]; data["noneSince"] == "" {
			data["noneSince"] = now
		}
	}
	cm.Data = data
	if apierrors.IsNotFound(err) {
		err = r.Client.Create(ctx, &cm)
	} else {
		err = r.Client.Update(ctx, &cm)
	}
	return ctrl.Result{RequeueAfter: r.Period}, err
}

// needsKubeEdge reports whether a node runs edgecore or, while it is being switched, may do so again.
// An edge node of neither kind has not reported yet: it counts too.
func needsKubeEdge(n *corev1.Node, now time.Time) bool {
	ends, begun := switchEnds(n)
	switching := n.Labels[edgev1.LabelSwitch] != "" && !(begun && now.After(ends))
	return nodes.IsKubeEdge(n) || nodes.HasEdgeRole(n) && !nodes.IsEdge(n) || switching
}

// SetupWithManager registers the controller.
func (r *CountReconciler) SetupWithManager(mgr ctrl.Manager) error {
	needs := func(o client.Object) bool { return needsKubeEdge(o.(*corev1.Node), r.Clock.Now()) }
	return ctrl.NewControllerManagedBy(mgr).
		Named("kubeedge-nodes").
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
			return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: CountName}}}
		}), builder.WithPredicates(predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool { return needs(e.ObjectOld) != needs(e.ObjectNew) },
			DeleteFunc: func(e event.DeleteEvent) bool { return needs(e.Object) },
		})).
		Complete(r)
}
