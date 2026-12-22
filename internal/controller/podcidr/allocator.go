package podcidr

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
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
	// DefaultRange serves nodes in no site, or in a Site without a range. Without one they
	// get no podCIDR: they keep the pending taint, and an event says why.
	DefaultRange netip.Prefix
	Reserved     Reserved
	// Retry is the requeue interval of a node left without a podCIDR.
	Retry time.Duration

	// assumed holds blocks given to nodes that the cache may not show yet.
	assumed map[string]assumption
}

type assumption struct {
	uid  types.UID
	cidr netip.Prefix
}

// Reconcile implements reconcile.Reconciler for Nodes.
func (a *Allocator) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if a.assumed == nil {
		a.assumed = map[string]assumption{}
	}
	var n corev1.Node
	if err := a.Client.Get(ctx, req.NamespacedName, &n); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !wantsPodCIDR(&n) {
		return ctrl.Result{}, nil
	}
	orig := n.DeepCopy()
	if n.Spec.PodCIDR == "" {
		cidr, problem, err := a.pick(ctx, &n)
		if err != nil {
			return ctrl.Result{}, err
		}
		if problem != "" {
			a.Recorder.Eventf(&n, nil, corev1.EventTypeWarning, "NoPodCIDR", "Allocate", "%s", problem)
			return ctrl.Result{RequeueAfter: a.Retry}, nil
		}
		n.Spec.PodCIDR = cidr.String()
		n.Spec.PodCIDRs = []string{cidr.String()}
		a.assumed[n.Name] = assumption{uid: n.UID, cidr: cidr}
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

// pick returns a free block for a node, or the problem that leaves it without one.
func (a *Allocator) pick(ctx context.Context, n *corev1.Node) (netip.Prefix, string, error) {
	if as, ok := a.assumed[n.Name]; ok && as.uid == n.UID {
		return as.cidr, "", nil // an earlier write of this node failed or is not in the cache yet
	}
	var sites edgev1.SiteList
	if err := a.Client.List(ctx, &sites, client.UnsafeDisableDeepCopy); err != nil {
		return netip.Prefix{}, "", err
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
	if !rng.IsValid() {
		return netip.Prefix{}, "the node has no Site with a podCIDR range, and 2k8s-hub has no --default-pod-cidr", nil
	}
	var all corev1.NodeList
	if err := a.Client.List(ctx, &all, client.UnsafeDisableDeepCopy); err != nil {
		return netip.Prefix{}, "", err
	}
	used := a.usedWithAssumed(all.Items)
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
	live := map[string]*corev1.Node{}
	for i := range all {
		if _, ok := a.assumed[all[i].Name]; ok {
			live[all[i].Name] = &all[i]
		}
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
		For(&corev1.Node{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return wantsPodCIDR(o.(*corev1.Node))
		}))).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(a)
}
