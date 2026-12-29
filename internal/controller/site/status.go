// Package site keeps Sites: it creates one per site label in use, reports their status,
// and copies their settings onto their nodes.
package site

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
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
	// NoPodCIDRs leaves out what is about the Site's range: it is not used.
	NoPodCIDRs bool
	// Period is how often a Site is counted again: tunnels come and go without an event.
	Period time.Duration
}

// Reconcile implements reconcile.Reconciler for Sites.
func (r *StatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var list corev1.NodeList // only read
	if err := r.Client.List(ctx, &list, client.MatchingLabels{edgev1.LabelSite: req.Name}, client.UnsafeDisableDeepCopy); err != nil {
		return ctrl.Result{}, err
	}
	mine := list.Items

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
		return ctrl.Result{}, client.IgnoreAlreadyExists(r.Client.Create(ctx, &s)) // its event fills the status
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	st := edgev1.SiteStatus{ObservedGeneration: s.Generation, Nodes: int32(len(mine)),
		Conditions: slices.Clone(s.Status.Conditions)}
	for i := range mine {
		n := &mine[i]
		if nodes.IsReady(n) {
			st.ReadyNodes++
		}
		if r.Tunnels.HasTunnel(n.Name) {
			st.ConnectedTunnels++
		}
	}
	if r.NoPodCIDRs {
		podcidr.NoRange(&st)
	} else if err := podcidr.SiteStatus(ctx, r.Client, r.Reserved, &s, mine, &st); err != nil {
		return ctrl.Result{}, err
	}
	if !equality.Semantic.DeepEqual(s.Status, st) {
		// Whole: a merge patch leaves out counts that are 0, and the CRD requires them.
		patch, err := json.Marshal([]any{map[string]any{"op": "add", "path": "/status", "value": st}})
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Client.Status().Patch(ctx, &s, client.RawPatch(types.JSONPatchType, patch)); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: r.Period}, nil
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
