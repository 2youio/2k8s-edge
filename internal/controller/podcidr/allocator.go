package podcidr

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// Allocator sets spec.podCIDR of new 2k8s-edge nodes. It must run on one hub at a time
// (leader election): two allocators could give one block to two nodes.
type Allocator struct {
	Client   client.Client
	Recorder nodes.Recorder
	// DefaultRange serves nodes in no site, or in a Site without a range.
	DefaultRange netip.Prefix
	Reserved     Reserved
	// Retry is the requeue interval of a node left without a podCIDR.
	Retry time.Duration

	mu sync.Mutex
	// assumed holds blocks given to nodes that the cache may not show yet.
	assumed map[string]assumption
}

type assumption struct {
	uid  types.UID
	cidr netip.Prefix
}

// Reconcile implements reconcile.Reconciler for Nodes.
func (a *Allocator) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	var n corev1.Node
	if err := a.Client.Get(ctx, req.NamespacedName, &n); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !nodes.IsEdge(&n) || n.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	orig := n.DeepCopy()
	if n.Spec.PodCIDR == "" {
		cidr, problem, err := a.pick(ctx, &n)
		if err != nil {
			return ctrl.Result{}, err
		}
		if problem != "" {
			a.Recorder.Eventf(&n, corev1.EventTypeWarning, "NoPodCIDR", "%s", problem)
			return ctrl.Result{RequeueAfter: a.Retry}, nil
		}
		n.Spec.PodCIDR = cidr.String()
		n.Spec.PodCIDRs = []string{cidr.String()}
		a.assumed[n.Name] = assumption{uid: n.UID, cidr: cidr}
	}
	n.Spec.Taints = slices.DeleteFunc(n.Spec.Taints, func(t corev1.Taint) bool { return t.Key == edgev1.TaintPodCIDRPending })
	if n.Spec.PodCIDR == orig.Spec.PodCIDR && len(n.Spec.Taints) == len(orig.Spec.Taints) {
		return ctrl.Result{}, nil
	}
	// On an error the block stays assumed: the write may have reached the apiserver.
	return ctrl.Result{}, a.Client.Patch(ctx, &n, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
}

// pick returns a free block for a node, or the problem that leaves it without one.
func (a *Allocator) pick(ctx context.Context, n *corev1.Node) (netip.Prefix, string, error) {
	var all corev1.NodeList
	if err := a.Client.List(ctx, &all); err != nil {
		return netip.Prefix{}, "", err
	}
	var sites edgev1.SiteList
	if err := a.Client.List(ctx, &sites); err != nil {
		return netip.Prefix{}, "", err
	}
	used := a.usedWithAssumed(all.Items)
	if as, ok := a.assumed[n.Name]; ok && as.uid == n.UID {
		return as.cidr, "", nil // an earlier write of this node failed or is not in the cache yet
	}
	reserved, err := a.Reserved(ctx)
	if err != nil {
		return netip.Prefix{}, "", err
	}

	rng, mask, name := a.DefaultRange, int(edgev1.DefaultNodeCIDRMaskSize), "the default edge range"
	ownRange := false
	if site := n.Labels[edgev1.LabelSite]; site != "" {
		i := slices.IndexFunc(sites.Items, func(s edgev1.Site) bool { return s.Name == site })
		if i < 0 {
			return netip.Prefix{}, fmt.Sprintf("Site %s does not exist yet", site), nil
		}
		s := &sites.Items[i]
		if r, ok := SiteRange(s); ok {
			if c := Conflict(s, sites.Items, reserved); c != "" {
				return netip.Prefix{}, fmt.Sprintf("Site %s: %s", site, c), nil
			}
			rng, mask, name, ownRange = r, s.Spec.MaskSize(), "the range of Site "+site, true
		}
	}
	if !ownRange {
		used = append(used, reserved...)
		for i := range sites.Items {
			if r, ok := SiteRange(&sites.Items[i]); ok {
				used = append(used, r)
			}
		}
	}
	cidr, ok := Next(rng, mask, used)
	if !ok {
		return netip.Prefix{}, fmt.Sprintf("no free /%d in %s (%s)", mask, name, rng), nil
	}
	return cidr, "", nil
}

// usedWithAssumed returns the podCIDRs in use, with the assumed ones not yet in the cache.
func (a *Allocator) usedWithAssumed(all []corev1.Node) []netip.Prefix {
	if a.assumed == nil {
		a.assumed = map[string]assumption{}
	}
	live := map[string]*corev1.Node{}
	for i := range all {
		live[all[i].Name] = &all[i]
	}
	used := Used(all)
	for name, as := range a.assumed {
		if n := live[name]; n == nil || n.UID != as.uid || n.Spec.PodCIDR != "" {
			delete(a.assumed, name)
			continue
		}
		used = append(used, as.cidr)
	}
	return used
}

// SetupWithManager registers the allocator, one node at a time.
func (a *Allocator) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("edge-podcidr").
		For(&corev1.Node{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(a)
}
