package csr

import (
	"context"
	"errors"
	"strings"
	"time"

	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/pki"
)

// NodeReconciler gives new 2k8s-edge nodes the edge role, and deletes the certificate requests
// that a removed one leaves. Its tunnel is closed by the hubs themselves.
type NodeReconciler struct {
	Client  client.Client
	Tunnels nodes.Tunnels

	// removed is when nodes were whose requests are still to be deleted: a node that joins
	// again meanwhile must not be taken for the old one. There is one worker.
	removed map[string]time.Time
}

// Reconcile implements reconcile.Reconciler for Nodes.
func (r *NodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var n corev1.Node
	err := r.Client.Get(ctx, req.NamespacedName, &n)
	if apierrors.IsNotFound(err) {
		return ctrl.Result{}, r.remove(ctx, req.Name)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	delete(r.removed, req.Name)
	if !r.needsRole(&n) {
		return ctrl.Result{}, nil
	}
	orig := n.DeepCopy()
	metav1.SetMetaDataLabel(&n.ObjectMeta, edgev1.LabelEdgeRole, "")
	return ctrl.Result{}, r.Client.Patch(ctx, &n, client.MergeFrom(orig))
}

func (r *NodeReconciler) remove(ctx context.Context, node string) error {
	at, ok := r.removed[node]
	if !ok {
		log.FromContext(ctx).Info("node removed: deleting its certificate requests")
		at = time.Now()
		r.removed[node] = at
	}
	if err := r.deleteRequests(ctx, node, at); err != nil {
		return err
	}
	delete(r.removed, node)
	return nil
}

// deleteRequests deletes the requests that a node made, and those for it with a bootstrap
// token, before its removal.
func (r *NodeReconciler) deleteRequests(ctx context.Context, node string, at time.Time) error {
	var list certv1.CertificateSigningRequestList
	if err := r.Client.List(ctx, &list, client.UnsafeDisableDeepCopy); err != nil {
		return err
	}
	var errs []error
	for i := range list.Items {
		if csr := &list.Items[i]; !csr.CreationTimestamp.After(at) && isOf(csr, node) {
			errs = append(errs, client.IgnoreNotFound(r.Client.Delete(ctx, csr)))
		}
	}
	return errors.Join(errs...)
}

// isOf reports whether a request is a node's. It parses only those made with a bootstrap token.
func isOf(csr *certv1.CertificateSigningRequest, node string) bool {
	user := csr.Spec.Username
	if strings.HasPrefix(user, edgev1.BootstrapUserPrefix) {
		cr, err := pki.ParseRequest(csr.Spec.Request)
		if err != nil {
			return false
		}
		user = cr.Subject.CommonName
	}
	return user == edgev1.NodeUserPrefix+node
}

// needsRole goes by the tunnel too: a node can leave the other label out, and would then pass
// for a core node. The change of EdgeConnected brings its Node here once the tunnel is up.
func (r *NodeReconciler) needsRole(n *corev1.Node) bool {
	_, ok := n.Labels[edgev1.LabelEdgeRole]
	return !ok && (nodes.IsEdge(n) || r.Tunnels.HasTunnel(n.Name))
}

// wasEdge goes by the role too: a node can take the other label off itself.
func wasEdge(o client.Object) bool {
	n, ok := o.(*corev1.Node)
	if !ok {
		return false
	}
	_, role := n.Labels[edgev1.LabelEdgeRole]
	return role || nodes.IsEdge(n)
}

// SetupWithManager registers the controller.
func (r *NodeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.removed = map[string]time.Time{}
	needs := func(o client.Object) bool { n, ok := o.(*corev1.Node); return ok && r.needsRole(n) }
	return ctrl.NewControllerManagedBy(mgr).
		Named("edge-node").
		For(&corev1.Node{}, builder.WithPredicates(predicate.Funcs{
			CreateFunc: func(e event.CreateEvent) bool { return needs(e.Object) },
			UpdateFunc: func(e event.UpdateEvent) bool { return needs(e.ObjectNew) },
			DeleteFunc: func(e event.DeleteEvent) bool { return wasEdge(e.Object) },
		})).
		Complete(r)
}
