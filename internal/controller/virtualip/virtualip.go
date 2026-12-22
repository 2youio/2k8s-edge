// Package virtualip gives each 2k8s-edge node an address of a range that exists nowhere: the
// control plane dials it for the node's kubelet, and the hubs take the connection.
package virtualip

import (
	"context"
	"net/netip"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/controller/podcidr"
	"github.com/2youio/2k8s-edge/internal/redirect"
)

// Allocator keeps LabelVirtualIP on the 2k8s-edge nodes. It must run on one hub at a time, one
// node at a time: two could give one address to two nodes.
type Allocator struct {
	Client   client.Client
	Recorder events.EventRecorder
	// Range is where the addresses are from. Without one the labels are removed.
	Range netip.Prefix
	// Retry is the requeue interval of a node left without an address.
	Retry time.Duration

	// assumed holds addresses given to nodes that the cache may not show yet.
	assumed nodes.Assumed[netip.Addr]
}

// Reconcile implements reconcile.Reconciler for Nodes.
func (a *Allocator) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var n corev1.Node
	if err := a.Client.Get(ctx, req.NamespacedName, &n); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !nodes.IsEdge(&n) || n.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	orig := n.DeepCopy()
	if !a.Range.IsValid() {
		if _, ok := n.Labels[edgev1.LabelVirtualIP]; !ok {
			return ctrl.Result{}, nil
		}
		delete(n.Labels, edgev1.LabelVirtualIP)
		return ctrl.Result{}, a.patch(ctx, &n, orig)
	}
	if good, err := a.good(ctx, &n); good || err != nil {
		return ctrl.Result{}, err
	}
	ip, ok, err := a.pick(ctx, &n)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !ok {
		a.Recorder.Eventf(&n, nil, corev1.EventTypeWarning, "NoVirtualIP", "Allocate",
			"no free address in %s: exec, logs, port-forward and metrics do not reach this node", a.Range)
		return ctrl.Result{RequeueAfter: a.Retry}, nil
	}
	a.assumed.Put(&n, ip)
	n.Labels[edgev1.LabelVirtualIP] = ip.String()
	return ctrl.Result{}, a.patch(ctx, &n, orig)
}

func (a *Allocator) patch(ctx context.Context, n, orig *corev1.Node) error {
	return a.Client.Patch(ctx, n, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
}

// good reports whether n has an address of the range that no older node has.
func (a *Allocator) good(ctx context.Context, n *corev1.Node) (bool, error) {
	own, ok := nodes.VirtualIP(n)
	if !ok || !a.Range.Contains(own) || own == redirect.Probe(a.Range) {
		return false, nil
	}
	var same corev1.NodeList
	if err := a.Client.List(ctx, &same, client.MatchingFields{indexKey: own.String()}, client.UnsafeDisableDeepCopy); err != nil {
		return false, err
	}
	return !slices.ContainsFunc(same.Items, func(o corev1.Node) bool { return o.Name != n.Name && nodes.Older(&o, n) }), nil
}

// pick returns a free address for a node.
func (a *Allocator) pick(ctx context.Context, n *corev1.Node) (netip.Addr, bool, error) {
	var all corev1.NodeList
	if err := a.Client.List(ctx, &all, client.UnsafeDisableDeepCopy); err != nil {
		return netip.Addr{}, false, err
	}
	used := []netip.Prefix{single(redirect.Probe(a.Range))}
	for i := range all.Items {
		if ip, ok := nodes.VirtualIP(&all.Items[i]); ok && all.Items[i].Name != n.Name {
			used = append(used, single(ip))
		}
	}
	for _, ip := range a.assumed.Others(n, all.Items, func(o *corev1.Node, ip netip.Addr) bool { return o.Labels[edgev1.LabelVirtualIP] == ip.String() }) {
		used = append(used, single(ip))
	}
	if ip, ok := a.assumed.Get(n); ok && !slices.Contains(used, single(ip)) {
		return ip, true, nil
	}
	p, ok := podcidr.Next(a.Range, 32, used)
	return p.Addr(), ok, nil
}

func single(ip netip.Addr) netip.Prefix { return netip.PrefixFrom(ip, 32) }

// indexKey indexes the edge nodes in the cache by their address.
const indexKey = "virtualIP"

func index(o client.Object) []string { return nodes.VirtualIPKeys(o.(*corev1.Node)) }

// SetupWithManager registers the allocator, one node at a time.
func (a *Allocator) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &corev1.Node{}, indexKey, index); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("edge-virtual-ip").
		For(&corev1.Node{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return nodes.IsEdge(o.(*corev1.Node))
		}), predicate.LabelChangedPredicate{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(a)
}
