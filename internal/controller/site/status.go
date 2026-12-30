// Package site keeps Sites: it reports their status, makes their Calico IPPools, copies their settings
// onto their nodes, and gives these the zone of their site.
package site

import (
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	"github.com/2youio/2k8s-edge/internal/controller/podcidr"
	"github.com/2youio/2k8s-edge/internal/controller/sitesettings"
)

// StatusReconciler keeps the status of Sites, and their IPPools with the settings for it. It sees to one
// Site at a time.
type StatusReconciler struct {
	Client   client.Client
	Tunnels  nodes.Tunnels
	Reserved podcidr.Reserved
	// Settings are those of all Sites.
	Settings func(context.Context) (sitesettings.Settings, error)
	Pools    *Pools
	// NoPodCIDRs says that no podCIDRs come from the Site's range.
	NoPodCIDRs bool
	// Period is how often a Site is looked at again: tunnels come and go without an event, and so do
	// the ranges and settings that its pool depends on.
	Period time.Duration
}

// Reconcile implements reconcile.Reconciler for Sites.
func (r *StatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var s edgev1.Site
	if err := r.Client.Get(ctx, req.NamespacedName, &s); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	again, err := r.reconcile(ctx, &s)
	return ctrl.Result{RequeueAfter: again}, client.IgnoreNotFound(err)
}

func (r *StatusReconciler) reconcile(ctx context.Context, s *edgev1.Site) (time.Duration, error) {
	leaving := s.DeletionTimestamp != nil
	switch has := slices.Contains(s.Finalizers, edgev1.FinalizerSite); {
	case leaving && !has:
		return 0, nil
	case !leaving && !has:
		from := s.DeepCopy()
		s.Finalizers = append(s.Finalizers, edgev1.FinalizerSite)
		if err := nodes.Patch(ctx, r.Client, s, from); err != nil {
			return 0, err
		}
	}
	var list corev1.NodeList // only read
	if err := r.Client.List(ctx, &list, client.MatchingLabels{edgev1.LabelSite: s.Name}, client.UnsafeDisableDeepCopy); err != nil {
		return 0, err
	}
	mine := list.Items
	st := edgev1.SiteStatus{ObservedGeneration: s.Generation, Nodes: int32(len(mine)), Conditions: slices.Clone(s.Status.Conditions),
		PodCIDR: s.Status.PodCIDR, NodeCIDRMaskSize: s.Status.NodeCIDRMaskSize, IPPool: s.Status.IPPool}
	for i := range mine {
		n := &mine[i]
		if nodes.IsReady(n) {
			st.ReadyNodes++
		}
		if r.Tunnels.HasTunnel(n.Name) {
			st.ConnectedTunnels++
		}
	}
	set, err := r.Settings(ctx)
	if err != nil {
		return 0, err
	}
	again := r.Period
	var why problem
	switch {
	case leaving:
		var soon time.Duration
		var done bool
		if why, soon, done, err = r.Pools.release(ctx, s); err != nil {
			return 0, err
		}
		if done {
			from := s.DeepCopy()
			s.Finalizers = slices.DeleteFunc(s.Finalizers, func(f string) bool { return f == edgev1.FinalizerSite })
			return 0, nodes.Patch(ctx, r.Client, s, from)
		}
		if soon > 0 {
			again = min(again, soon)
		}
	case set.Pools:
		if why, err = r.Pools.ensure(ctx, s, set, &st); err != nil {
			return 0, err
		}
		size := int32(0)
		if st.NodeCIDRMaskSize != nil {
			size = *st.NodeCIDRMaskSize
		}
		setCondition(&st, s, edgev1.SiteIPPoolReady, why, fmt.Sprintf("IPPool %s has %s, in blocks of /%d", st.IPPool, st.PodCIDR, size))
	default:
		meta.RemoveStatusCondition(&st.Conditions, edgev1.SiteIPPoolReady)
	}
	if err := podcidr.SiteStatus(ctx, r.Client, r.Reserved, r.NoPodCIDRs || set.Pools || podcidr.HasPool(s), s, mine, &st); err != nil {
		return 0, err
	}
	for _, c := range st.Conditions {
		if (c.Type == edgev1.SiteRangeConflict || c.Type == edgev1.SiteRangeFull) && c.Status == metav1.ConditionTrue && why.reason == "" {
			why = problem{c.Reason, c.Message}
		}
	}
	setCondition(&st, s, edgev1.SiteReady, why, "nodes can join")
	if equality.Semantic.DeepEqual(s.Status, st) {
		return again, nil
	}
	return again, writeStatus(ctx, r.Client, s, &st)
}

// setCondition sets a condition to True, or with a problem to False.
func setCondition(st *edgev1.SiteStatus, s *edgev1.Site, condition string, why problem, good string) {
	c := metav1.Condition{Type: condition, Status: metav1.ConditionTrue, Reason: edgev1.ReasonReady, Message: good, ObservedGeneration: s.Generation}
	if why.reason != "" {
		c.Status, c.Reason, c.Message = metav1.ConditionFalse, why.reason, why.message
	}
	meta.SetStatusCondition(&st.Conditions, c)
}

// SetupWithManager registers the controller; a node wakes the Sites it is or was in.
func (r *StatusReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("site-status").
		For(&edgev1.Site{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})). // as a deletion does, too
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(siteOf),
			builder.WithPredicates(predicate.Funcs{UpdateFunc: siteStatusChanged})).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}

// siteOf maps a node to its Site; for updates the handler maps the old and the new node.
func siteOf(_ context.Context, o client.Object) []reconcile.Request {
	name := o.GetLabels()[edgev1.LabelSite]
	if name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: name}}}
}

// siteStatusChanged passes node updates that change a Site's status.
func siteStatusChanged(e event.UpdateEvent) bool {
	o, n := e.ObjectOld.(*corev1.Node), e.ObjectNew.(*corev1.Node)
	return o.Labels[edgev1.LabelSite] != n.Labels[edgev1.LabelSite] ||
		nodes.IsReady(o) != nodes.IsReady(n) || o.Spec.PodCIDR != n.Spec.PodCIDR
}
