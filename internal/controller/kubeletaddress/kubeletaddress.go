// Package kubeletaddress says on edge Nodes why the core cannot dial their kubelets: 2k8s-hub finds
// a node by its InternalIP alone, on one port for all.
package kubeletaddress

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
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

// Reconciler keeps the condition EdgeKubeletUnreachable.
type Reconciler struct {
	Client   client.Client
	Recorder events.EventRecorder
	// Port is the one of all edge nodes' kubelets.
	Port int
}

// Reconcile implements reconcile.Reconciler for Nodes.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var n corev1.Node
	if err := r.Client.Get(ctx, req.NamespacedName, &n); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	reason, message, err := r.problem(ctx, &n)
	if err != nil {
		return ctrl.Result{}, err
	}
	want := corev1.NodeCondition{Type: edgev1.ConditionEdgeKubeletUnreachable, Status: corev1.ConditionTrue, Reason: reason, Message: message}
	if reason == "" {
		want.Status, want.Reason, want.Message = corev1.ConditionFalse, edgev1.ReasonReachable, "No other edge node has the address of this one"
	}
	orig := n.DeepCopy()
	had := nodes.Condition(orig, want.Type)
	if had == nil && reason == "" || !nodes.SetCondition(&n, want, metav1.Now()) {
		return ctrl.Result{}, nil
	}
	if err := r.Client.Status().Patch(ctx, &n, client.StrategicMergeFrom(orig)); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if reason != "" && (had == nil || had.Reason != reason) {
		log.FromContext(ctx).Info("the core cannot reach the node's kubelet", "reason", reason, "why", message)
		r.Recorder.Eventf(&n, nil, corev1.EventTypeWarning, reason, "FindKubelet", "%s", message)
	}
	return ctrl.Result{}, nil
}

// problem returns why the core cannot dial a node's kubelet, "" if nothing speaks against it.
func (r *Reconciler) problem(ctx context.Context, n *corev1.Node) (reason, message string, err error) {
	const lost = "exec, logs, port-forward and metrics do not work: "
	ip := nodes.KubeletAddress(n)
	if !ip.IsValid() { // no edge node, or one that has not reported yet
		return "", "", nil
	}
	same, err := r.at(ctx, ip.String())
	if err != nil {
		return "", "", err
	}
	if len(same) > 1 {
		return edgev1.ReasonAddressShared, lost + fmt.Sprintf("%s is the InternalIP of more than one edge node, and 2k8s-hub refuses connections to all of them: %s", ip, nodes.Names(same)), nil
	}
	if port := nodes.KubeletPort(n); port != r.Port {
		return edgev1.ReasonOtherPort, lost + fmt.Sprintf("the kubelet's port is %d, and not that of all edge nodes, %d: set it in the ConfigMap %s/%s",
			port, r.Port, edgev1.Namespace, edgev1.KubeletConfigName), nil
	}
	return "", "", nil
}

// at returns the names of the edge nodes with an address.
func (r *Reconciler) at(ctx context.Context, ip string) ([]string, error) {
	var list corev1.NodeList
	if err := r.Client.List(ctx, &list, client.MatchingFields{indexKey: ip}, client.UnsafeDisableDeepCopy); err != nil {
		return nil, err
	}
	var names []string
	for i := range list.Items {
		names = append(names, list.Items[i].Name)
	}
	return names, nil
}

// indexKey indexes the edge nodes in the cache by their address.
const indexKey = "kubeletAddress"

func index(o client.Object) []string { return nodes.KubeletAddressKeys(o.(*corev1.Node)) }

type queue = workqueue.TypedRateLimitingInterface[reconcile.Request]

// enqueue queues a node and those that have, or had, an address together with it.
func (r *Reconciler) enqueue(ctx context.Context, q queue, versions ...client.Object) {
	add := func(name string) { q.Add(reconcile.Request{NamespacedName: types.NamespacedName{Name: name}}) }
	add(versions[0].GetName())
	for _, v := range versions {
		for _, ip := range index(v) {
			names, err := r.at(ctx, ip)
			if err != nil { // the cache has stopped
				log.FromContext(ctx).Error(err, "nodes by address")
			}
			for _, name := range names {
				add(name)
			}
		}
	}
}

// says is what this controller goes by.
func says(o client.Object) string {
	n := o.(*corev1.Node)
	return fmt.Sprint(index(n), nodes.KubeletPort(n), nodes.Condition(n, edgev1.ConditionEdgeKubeletUnreachable) != nil)
}

// SetupWithManager registers the controller.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &corev1.Node{}, indexKey, index); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("edge-kubelet-address").
		Watches(&corev1.Node{}, handler.Funcs{
			CreateFunc: func(ctx context.Context, e event.CreateEvent, q queue) {
				if e.IsInInitialList { // so are the others
					q.Add(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(e.Object)})
					return
				}
				r.enqueue(ctx, q, e.Object)
			},
			UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q queue) {
				if says(e.ObjectOld) != says(e.ObjectNew) {
					r.enqueue(ctx, q, e.ObjectNew, e.ObjectOld)
				}
			},
			DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q queue) { r.enqueue(ctx, q, e.Object) },
		}).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}
