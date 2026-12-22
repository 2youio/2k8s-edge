// Package site keeps Sites: it creates one per site label in use, reports their status,
// and copies their settings onto their nodes.
package site

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/controller/podcidr"
)

// StatusReconciler creates Sites for the labels in use and keeps their status.
type StatusReconciler struct {
	Client   client.Client
	Tunnels  nodes.Tunnels
	Reserved podcidr.Reserved
	// Period is how often a Site is counted again: tunnels come and go without an event.
	Period time.Duration
}

// Reconcile implements reconcile.Reconciler for Sites.
func (r *StatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var all corev1.NodeList
	if err := r.Client.List(ctx, &all); err != nil {
		return ctrl.Result{}, err
	}
	var mine []*corev1.Node
	for i := range all.Items {
		if all.Items[i].Labels[edgev1.LabelSite] == req.Name {
			mine = append(mine, &all.Items[i])
		}
	}

	var s edgev1.Site
	err := r.Client.Get(ctx, req.NamespacedName, &s)
	if apierrors.IsNotFound(err) {
		if len(mine) == 0 {
			return ctrl.Result{}, nil
		}
		if errs := validation.IsDNS1123Subdomain(req.Name); len(errs) > 0 {
			log.FromContext(ctx).Info("no Site for this label value", "site", req.Name, "why", strings.Join(errs, "; "))
			return ctrl.Result{}, nil
		}
		s = edgev1.Site{ObjectMeta: metav1.ObjectMeta{Name: req.Name}}
		if err := r.Client.Create(ctx, &s); err != nil && !apierrors.IsAlreadyExists(err) {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	st := edgev1.SiteStatus{ObservedGeneration: s.Generation, Nodes: int32(len(mine)),
		Conditions: slices.Clone(s.Status.Conditions)}
	for _, n := range mine {
		if nodes.IsReady(n) {
			st.ReadyNodes++
		}
		if r.Tunnels.HasTunnel(n.Name) {
			st.ConnectedTunnels++
		}
	}
	if err := r.rangeStatus(ctx, &s, &st, mine, all.Items); err != nil {
		return ctrl.Result{}, err
	}
	if !equality.Semantic.DeepEqual(s.Status, st) {
		s.Status = st
		if err := r.Client.Status().Update(ctx, &s); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: r.Period}, nil
}

// rangeStatus fills the part of the status about the Site's pod CIDR range.
func (r *StatusReconciler) rangeStatus(ctx context.Context, s *edgev1.Site, st *edgev1.SiteStatus, mine []*corev1.Node, all []corev1.Node) error {
	rng, ok := podcidr.SiteRange(s)
	if !ok {
		meta.RemoveStatusCondition(&st.Conditions, edgev1.SiteRangeFull)
		meta.RemoveStatusCondition(&st.Conditions, edgev1.SiteRangeConflict)
		return nil
	}
	for _, n := range mine {
		if c, ok := podcidr.NodeCIDR(n); ok && rng.Overlaps(c) {
			st.PodCIDRAllocations = append(st.PodCIDRAllocations, edgev1.PodCIDRAllocation{Node: n.Name, PodCIDR: c.String()})
		}
	}
	slices.SortFunc(st.PodCIDRAllocations, func(a, b edgev1.PodCIDRAllocation) int { return strings.Compare(a.Node, b.Node) })

	var sites edgev1.SiteList
	if err := r.Client.List(ctx, &sites); err != nil {
		return err
	}
	reserved, err := r.Reserved(ctx)
	if err != nil {
		return err
	}
	conflict := metav1.Condition{Type: edgev1.SiteRangeConflict, Status: metav1.ConditionFalse, Reason: "NoOverlap",
		ObservedGeneration: s.Generation}
	if msg := podcidr.Conflict(s, sites.Items, reserved); msg != "" {
		conflict.Status, conflict.Reason, conflict.Message = metav1.ConditionTrue, "Overlap", msg
	}
	meta.SetStatusCondition(&st.Conditions, conflict)

	mask := s.Spec.MaskSize()
	free := podcidr.Free(rng, mask, podcidr.Used(all))
	st.PodCIDRsFree = &free
	full := metav1.Condition{Type: edgev1.SiteRangeFull, Status: metav1.ConditionFalse, Reason: "BlocksFree",
		Message: fmt.Sprintf("%d free /%d in %s", free, mask, rng), ObservedGeneration: s.Generation}
	if free == 0 {
		full.Status, full.Reason = metav1.ConditionTrue, "NoFreeBlock"
	}
	meta.SetStatusCondition(&st.Conditions, full)
	return nil
}

// SetupWithManager registers the controller; a node wakes the Sites it is or was in.
func (r *StatusReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("site-status").
		For(&edgev1.Site{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(siteOf),
			builder.WithPredicates(predicate.Funcs{UpdateFunc: siteStatusChanged})).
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
