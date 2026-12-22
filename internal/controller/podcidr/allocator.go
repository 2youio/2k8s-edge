package podcidr

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"sync"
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
)

// Allocator sets spec.podCIDR of new 2k8s-edge nodes. It must run on one hub at a time
// (leader election), one node at a time: two could give one block to two nodes.
type Allocator struct {
	Client   client.Client
	Recorder events.EventRecorder
	// DefaultRange serves nodes in no site, or in a Site without a range. Without one they get no
	// podCIDR here.
	DefaultRange netip.Prefix
	Reserved     Reserved
	// Retry is the requeue interval of a node left without a podCIDR.
	Retry time.Duration

	mu sync.Mutex // of the two below: Renew is called from another controller
	// assumed holds blocks given to nodes that the cache may not show yet.
	assumed nodes.Assumed[netip.Prefix]
	// renewed holds blocks for Nodes that are made anew, until Release.
	renewed nodes.Assumed[netip.Prefix]
}

// eventGrace is how old a node without a podCIDR gets before an event says so: its Site may be
// made meanwhile, or kube-controller-manager may give it one.
const eventGrace = time.Minute

// Reconcile implements reconcile.Reconciler for Nodes.
func (a *Allocator) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var n corev1.Node
	if err := a.Client.Get(ctx, req.NamespacedName, &n); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !wantsPodCIDR(&n) {
		return ctrl.Result{}, nil
	}
	orig := n.DeepCopy()
	if n.Spec.PodCIDR == "" {
		cidr, problem, err := a.take(ctx, &n, &a.assumed)
		if err != nil {
			return ctrl.Result{}, err
		}
		if young := eventGrace - time.Since(n.CreationTimestamp.Time); problem != "" && young > 0 {
			return ctrl.Result{RequeueAfter: young}, nil
		}
		if problem != "" {
			a.Recorder.Eventf(&n, nil, corev1.EventTypeWarning, "NoPodCIDR", "Allocate", "%s", problem)
			return ctrl.Result{RequeueAfter: a.Retry}, nil
		}
		SetNodeCIDR(&n, cidr)
	}
	n.Spec.Taints = slices.DeleteFunc(n.Spec.Taints, isPending)
	// On an error the block stays assumed: the write may have reached the apiserver.
	return ctrl.Result{}, a.Client.Patch(ctx, &n, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
}

// wantsPodCIDR reports whether the allocator has something to do for a node.
func wantsPodCIDR(n *corev1.Node) bool {
	return nodes.IsEdge(n) && n.DeletionTimestamp == nil &&
		(n.Spec.PodCIDR == "" || slices.ContainsFunc(n.Spec.Taints, isPending))
}

func isPending(t corev1.Taint) bool { return t.Key == edgev1.TaintPodCIDRPending }

// take picks a block for a node and holds it in held, or returns the problem that leaves the node
// without one.
func (a *Allocator) take(ctx context.Context, n *corev1.Node, held *nodes.Assumed[netip.Prefix]) (netip.Prefix, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if cidr, ok := held.Get(n); ok {
		return cidr, "", nil
	}
	cidr, problem, err := a.pick(ctx, n)
	if err == nil && problem == "" {
		held.Put(n, cidr)
	}
	return cidr, problem, err
}

// pick returns a free block for a node, or the problem that leaves it without one.
func (a *Allocator) pick(ctx context.Context, n *corev1.Node) (netip.Prefix, string, error) {
	r, problem, err := a.rangeOf(ctx, n)
	if err != nil || problem != "" {
		return netip.Prefix{}, problem, err
	}
	if !r.IsValid() {
		return netip.Prefix{}, "the node has no Site with a podCIDR range, and 2k8s-hub has no --default-pod-cidr", nil
	}
	var all corev1.NodeList
	if err := a.Client.List(ctx, &all, client.UnsafeDisableDeepCopy); err != nil {
		return netip.Prefix{}, "", err
	}
	shown := func(o *corev1.Node, _ netip.Prefix) bool { return o.Spec.PodCIDR != "" }
	used := slices.Concat(Used(all.Items), a.assumed.Others(n, all.Items, shown), a.renewed.AllOthers(n), r.others)
	cidr, ok := Next(r.Prefix, r.mask, used)
	if !ok {
		return netip.Prefix{}, fmt.Sprintf("no free /%d in %s (%s)", r.mask, r.name, r), nil
	}
	return cidr, "", nil
}

// nodeRange is where a node gets its podCIDR from; without a valid Prefix it gets none here.
type nodeRange struct {
	netip.Prefix
	mask int
	name string
	// others are ranges in it that are not for this node.
	others []netip.Prefix
}

// rangeOf returns the range for a node, or the problem that leaves it without one.
func (a *Allocator) rangeOf(ctx context.Context, n *corev1.Node) (nodeRange, string, error) {
	var sites edgev1.SiteList
	if err := a.Client.List(ctx, &sites, client.UnsafeDisableDeepCopy); err != nil {
		return nodeRange{}, "", err
	}
	reserved, err := a.Reserved(ctx)
	if err != nil {
		return nodeRange{}, "", err
	}
	if site := n.Labels[edgev1.LabelSite]; site != "" {
		i := slices.IndexFunc(sites.Items, func(s edgev1.Site) bool { return s.Name == site })
		if i < 0 {
			return nodeRange{}, fmt.Sprintf("Site %s does not exist yet", site), nil
		}
		s := &sites.Items[i]
		if r, ok := SiteRange(s); ok {
			if c := Conflict(s, sites.Items, reserved); c != "" {
				return nodeRange{}, fmt.Sprintf("Site %s: %s", site, c), nil
			}
			return nodeRange{Prefix: r, mask: s.Spec.MaskSize(), name: "the range of Site " + site}, "", nil
		}
	}
	if !a.DefaultRange.IsValid() {
		return nodeRange{}, "", nil
	}
	others := slices.Clone(reserved)
	for i := range sites.Items {
		if r, ok := SiteRange(&sites.Items[i]); ok {
			others = append(others, r)
		}
	}
	return nodeRange{Prefix: a.DefaultRange, mask: int(edgev1.DefaultNodeCIDRMaskSize), name: "the default edge range", others: others}, "", nil
}

// Misfit says why a node's podCIDR is not one that it would get here, "" if it is, or if it would
// get none; or it returns the problem that leaves its range unknown.
func (a *Allocator) Misfit(ctx context.Context, n *corev1.Node) (why, problem string, err error) {
	if n.Spec.PodCIDR == "" {
		return "", "", nil
	}
	r, problem, err := a.rangeOf(ctx, n)
	if err != nil || problem != "" || !r.IsValid() {
		return "", problem, err
	}
	own, ok := NodeCIDR(n)
	if ok && r.Bits() <= own.Bits() && r.Contains(own.Addr()) && !slices.ContainsFunc(r.others, own.Overlaps) {
		return "", "", nil
	}
	return fmt.Sprintf("its podCIDR %s is not of %s (%s)", n.Spec.PodCIDR, r.name, r), "", nil
}

// Renew picks the podCIDR for a Node that takes the place of n, or returns the problem that leaves
// it without one. No other node gets it until Release, even while neither Node is there.
func (a *Allocator) Renew(ctx context.Context, n *corev1.Node) (netip.Prefix, string, error) {
	return a.take(ctx, n, &a.renewed)
}

// Release ends Renew, when the cache shows the new Node, or there will be none.
func (a *Allocator) Release(n *corev1.Node) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.renewed.Drop(n)
}

// SetupWithManager registers the allocator, one node at a time.
func (a *Allocator) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("edge-podcidr").
		For(&corev1.Node{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return wantsPodCIDR(o.(*corev1.Node))
		}))).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(a)
}
