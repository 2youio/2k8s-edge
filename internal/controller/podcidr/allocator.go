package podcidr

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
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
	"github.com/2youio/2k8s-edge/internal/controller/sitesettings"
)

// Allocator lets new 2k8s-edge nodes begin: once the Site of a node is Ready, it sets spec.podCIDR and the
// zone, and takes off the taint. It must run on one hub at a time (leader election), one node at a time:
// two could give one block to two nodes.
type Allocator struct {
	Client   client.Client
	Recorder events.EventRecorder
	// DefaultRange serves nodes in no site, or in a Site without a range. Without one they get no
	// podCIDR here.
	DefaultRange netip.Prefix
	// NoPodCIDRs gives no node one: new ones only lose the taint.
	NoPodCIDRs bool
	Reserved   Reserved
	// Settings are those of all Sites: with pools, no podCIDR comes from a Site's range.
	Settings func(context.Context) (sitesettings.Settings, error)
	// Retry is the requeue interval of a node that has to wait.
	Retry time.Duration

	// assumed holds blocks given to nodes that the cache may not show yet.
	assumed nodes.Assumed[netip.Prefix]
}

// eventGrace is how old a node that waits gets before an event says so: its Site may be made
// meanwhile, or kube-controller-manager may give it a podCIDR.
const eventGrace = time.Minute

// Reconcile implements reconcile.Reconciler for Nodes.
func (a *Allocator) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var n corev1.Node
	if err := a.Client.Get(ctx, req.NamespacedName, &n); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !a.wants(&n) {
		return ctrl.Result{}, nil
	}
	set, err := a.Settings(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	problem, hasPool, err := a.siteProblem(ctx, &n, set.Pools)
	if err != nil {
		return ctrl.Result{}, err
	}
	if problem != "" {
		return a.wait(&n, "SiteNotReady", problem), nil
	}
	pools := set.Pools || hasPool
	orig := n.DeepCopy()
	if n.Spec.PodCIDR == "" && !a.none(&n, pools) {
		cidr, problem, err := a.take(ctx, &n, pools)
		if err != nil {
			return ctrl.Result{}, err
		}
		if problem != "" {
			return a.wait(&n, "NoPodCIDR", problem), nil
		}
		SetNodeCIDR(&n, cidr)
	}
	nodes.SetZone(&n) // before the first pod, so that its endpoints have it
	n.Spec.Taints = slices.DeleteFunc(n.Spec.Taints, nodes.IsPodCIDRPending)
	if equality.Semantic.DeepEqual(orig, &n) {
		return ctrl.Result{}, nil
	}
	// On an error the block stays assumed: the write may have reached the apiserver.
	return ctrl.Result{}, a.Client.Patch(ctx, &n, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
}

// wait has a node wait, with an event once it is old enough.
func (a *Allocator) wait(n *corev1.Node, reason, problem string) ctrl.Result {
	if young := eventGrace - time.Since(n.CreationTimestamp.Time); young > 0 {
		return ctrl.Result{RequeueAfter: young}
	}
	a.Recorder.Eventf(n, nil, corev1.EventTypeWarning, reason, "Allocate", "%s", problem)
	return ctrl.Result{RequeueAfter: a.Retry}
}

// siteProblem says why the node has to wait for its Site, "" if it has not to, or has none, and
// whether that Site has a pool.
func (a *Allocator) siteProblem(ctx context.Context, n *corev1.Node, pools bool) (problem string, hasPool bool, err error) {
	name := n.Labels[edgev1.LabelSite]
	if name == "" {
		return "", false, nil
	}
	var s edgev1.Site
	if err := a.Client.Get(ctx, client.ObjectKey{Name: name}, &s); apierrors.IsNotFound(err) {
		return fmt.Sprintf("there is no Site %s: make it, or correct the node's label %s", name, edgev1.LabelSite), false, nil
	} else if err != nil {
		return "", false, err
	}
	if s.DeletionTimestamp != nil {
		return fmt.Sprintf("Site %s is being deleted", name), false, nil
	}
	needs := []string{edgev1.SiteReady}
	if pools { // which may have been turned on since the Site was Ready
		needs = append(needs, edgev1.SiteIPPoolReady)
	}
	for _, t := range needs {
		c := meta.FindStatusCondition(s.Status.Conditions, t)
		if c == nil {
			return fmt.Sprintf("Site %s is not Ready yet", name), false, nil
		}
		// Whether a block is free, take sees better: this node may have the last one.
		if c.Status != metav1.ConditionTrue && c.Reason != edgev1.ReasonNoFreeBlock {
			return fmt.Sprintf("Site %s is not Ready: %s", name, c.Message), false, nil
		}
	}
	return "", HasPool(&s), nil
}

// none reports whether a node gets no podCIDR at all: with pools, only the default range gives them.
func (a *Allocator) none(n *corev1.Node, pools bool) bool {
	return a.NoPodCIDRs || pools && n.Labels[edgev1.LabelSite] != "" && !a.DefaultRange.IsValid()
}

// wants reports whether the allocator has something to do for a node.
func (a *Allocator) wants(n *corev1.Node) bool {
	return nodes.IsEdge(n) && n.DeletionTimestamp == nil &&
		(n.Spec.PodCIDR == "" && !a.NoPodCIDRs || nodes.PodCIDRPending(n))
}

// take picks a block for a node and assumes that it has it, or returns the problem that leaves the
// node without one.
func (a *Allocator) take(ctx context.Context, n *corev1.Node, pools bool) (netip.Prefix, string, error) {
	if cidr, ok := a.assumed.Get(n); ok {
		return cidr, "", nil
	}
	cidr, problem, err := a.pick(ctx, n, pools)
	if err == nil && problem == "" {
		a.assumed.Put(n, cidr)
	}
	return cidr, problem, err
}

// pick returns a free block for a node, or the problem that leaves it without one.
func (a *Allocator) pick(ctx context.Context, n *corev1.Node, pools bool) (netip.Prefix, string, error) {
	r, problem, err := a.rangeOf(ctx, n, pools)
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
	used := slices.Concat(Used(all.Items), a.assumed.Others(n, all.Items, shown), r.others)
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
func (a *Allocator) rangeOf(ctx context.Context, n *corev1.Node, pools bool) (nodeRange, string, error) {
	var sites edgev1.SiteList
	if err := a.Client.List(ctx, &sites, client.UnsafeDisableDeepCopy); err != nil {
		return nodeRange{}, "", err
	}
	reserved, err := a.Reserved(ctx)
	if err != nil {
		return nodeRange{}, "", err
	}
	if site := n.Labels[edgev1.LabelSite]; site != "" && !pools {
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
		for _, cidr := range []string{sites.Items[i].Spec.PodCIDR, sites.Items[i].Status.PodCIDR} {
			if r, ok := ParseIPv4(cidr); ok {
				others = append(others, r)
			}
		}
	}
	return nodeRange{Prefix: a.DefaultRange, mask: int(edgev1.DefaultNodeCIDRMaskSize), name: "the default edge range", others: others}, "", nil
}

// waiting returns the nodes of a Site that wait.
func (a *Allocator) waiting(ctx context.Context, o client.Object) []reconcile.Request {
	var list corev1.NodeList // only read
	if err := a.Client.List(ctx, &list, nodes.EdgeSelector, client.MatchingLabels{edgev1.LabelSite: o.GetName()},
		client.UnsafeDisableDeepCopy); err != nil {
		return nil
	}
	var out []reconcile.Request
	for i := range list.Items {
		if a.wants(&list.Items[i]) {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
	}
	return out
}

// readyChanged passes updates of a Site that change what siteProblem goes by.
func readyChanged(e event.UpdateEvent) bool {
	of := func(o client.Object) (out [2]metav1.ConditionStatus) {
		for i, t := range []string{edgev1.SiteReady, edgev1.SiteIPPoolReady} {
			if c := meta.FindStatusCondition(o.(*edgev1.Site).Status.Conditions, t); c != nil {
				out[i] = c.Status
			}
		}
		return out
	}
	return of(e.ObjectOld) != of(e.ObjectNew)
}

// SetupWithManager registers the allocator, one node at a time.
func (a *Allocator) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("edge-podcidr").
		For(&corev1.Node{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return a.wants(o.(*corev1.Node))
		}))).
		Watches(&edgev1.Site{}, handler.EnqueueRequestsFromMapFunc(a.waiting), builder.WithPredicates(predicate.Funcs{UpdateFunc: readyChanged})).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(a)
}
