package convert

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// record is the value of AnnotationConversion.
type record struct {
	// Build is the build label that the node had under KubeEdge.
	Build string `json:"build,omitempty"`
	// Labels and Taints are what a joining node gets and this one lacks. A kubelet gives them
	// only to a Node that it makes, so 2k8s-hub does it here, and a revert takes them off.
	Labels map[string]string `json:"labels,omitempty"`
	Taints []corev1.Taint    `json:"taints,omitempty"`
}

// ownKeys are the labels and annotations that only a 2k8s-edge node has.
var ownKeys = []string{edgev1.LabelEdgeAgent, edgev1.AnnotationTargetVersion, edgev1.AnnotationVersion, edgev1.AnnotationSettings,
	edgev1.AnnotationFailedTarget, edgev1.AnnotationAutonomySeconds, edgev1.AnnotationSiteLocal, edgev1.AnnotationConversion,
	edgev1.LabelConversion, edgev1.LabelHostStep}

// ownConditions are written by 2k8s-hub and the node agent.
var ownConditions = []corev1.NodeConditionType{edgev1.ConditionEdgeConnected, edgev1.ConditionEdgeSoftwareCurrent,
	edgev1.ConditionEdgeKubeletUnreachable}

// Prepare notes on a KubeEdge node, before it is switched, what it will get.
func (s *Settings) Prepare(n *corev1.Node) {
	r := record{Build: n.Labels[edgev1.LabelBuild], Labels: map[string]string{}}
	for k, v := range s.labels {
		if _, ok := n.Labels[k]; !ok { // the node's own win
			r.Labels[k] = v
		}
	}
	for _, t := range append([]corev1.Taint{{Key: edgev1.TaintPodCIDRPending, Effect: corev1.TaintEffectNoSchedule}}, s.taints...) {
		if !nodes.HasTaint(n, &t) {
			r.Taints = append(r.Taints, t)
		}
	}
	nodes.SetAnnotation(n, edgev1.AnnotationConversion, nodes.Encode(r))
	nodes.SetLabel(n, edgev1.LabelConversion, seal(n)+switching)
}

// switching ends LabelConversion while a node may change sides. A node can say itself that it
// runs KubeEdge's kubelet: without this it gets neither a token nor its taints taken off for it.
const switching = "-switching"

// Switching reports whether 2k8s-hub lets a node change sides.
func Switching(n *corev1.Node) bool {
	return strings.HasSuffix(n.Labels[edgev1.LabelConversion], switching)
}

// PrepareRevert lets a converted node go back.
func PrepareRevert(n *corev1.Node) {
	Settle(n)
	nodes.SetLabel(n, edgev1.LabelConversion, n.Labels[edgev1.LabelConversion]+switching)
}

// Settle keeps a node on its side: its host has decided.
func Settle(n *corev1.Node) {
	nodes.SetLabel(n, edgev1.LabelConversion, strings.TrimSuffix(n.Labels[edgev1.LabelConversion], switching))
}

// seal is the value of LabelConversion for a node's record.
func seal(n *corev1.Node) string {
	sum := sha256.Sum256([]byte(n.Name + "\n" + n.Annotations[edgev1.AnnotationConversion]))
	return hex.EncodeToString(sum[:20])
}

// readRecord returns a node's record as 2k8s-hub wrote it: an empty one if it was changed or is gone.
func readRecord(n *corev1.Node) record {
	if r, ok := nodes.Decode[record](n, edgev1.AnnotationConversion); ok && strings.TrimSuffix(n.Labels[edgev1.LabelConversion], switching) == seal(n) {
		return r
	}
	return record{}
}

// NodeReconciler makes a Node look like what runs on its host, whenever that changes: also when
// a switch ends only after its EdgeNodeUpgrade has given up on it.
type NodeReconciler struct {
	Client client.Client
}

// Reconcile implements reconcile.Reconciler for Nodes.
func (r *NodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var n corev1.Node
	if err := r.Client.Get(ctx, req.NamespacedName, &n); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	orig := n.DeepCopy()
	switch {
	case switchedTo2k8sEdge(&n):
		become2k8sEdge(&n)
	case switchedToKubeEdge(&n):
		becomeKubeEdge(&n)
	}
	if !equality.Semantic.DeepEqual(orig, &n) {
		return ctrl.Result{}, nodes.Patch(ctx, r.Client, &n, orig)
	}
	if staleConditions(&n) {
		n.Status.Conditions = slices.DeleteFunc(n.Status.Conditions, isOwn)
		return ctrl.Result{}, r.Client.Status().Patch(ctx, &n, client.StrategicMergeFrom(orig))
	}
	return ctrl.Result{}, nil
}

// switchedTo2k8sEdge reports whether a converted node has yet to become one in its labels.
func switchedTo2k8sEdge(n *corev1.Node) bool {
	return nodes.IsConversion(n) && !nodes.IsKubeEdge(n) && !nodes.IsEdge(n)
}

// switchedToKubeEdge reports whether a node that went back still has the labels of a 2k8s-edge node.
func switchedToKubeEdge(n *corev1.Node) bool {
	return nodes.IsKubeEdge(n) && nodes.IsEdge(n) && Switching(n)
}

func become2k8sEdge(n *corev1.Node) {
	r := readRecord(n)
	maps.Copy(n.Labels, r.Labels)
	n.Labels[edgev1.LabelEdgeAgent] = edgev1.EdgeAgent2k8sEdge
	for _, t := range r.Taints {
		nodes.AddTaint(n, &t)
	}
}

func becomeKubeEdge(n *corev1.Node) {
	r := readRecord(n)
	for k, v := range r.Labels {
		if n.Labels[k] == v {
			delete(n.Labels, k)
		}
	}
	for _, k := range ownKeys {
		delete(n.Labels, k)
		delete(n.Annotations, k)
	}
	n.Spec.Taints = slices.DeleteFunc(n.Spec.Taints, func(t corev1.Taint) bool {
		return t.Key == edgev1.TaintPodCIDRPending || slices.ContainsFunc(r.Taints, func(o corev1.Taint) bool { return o.MatchTaint(&t) })
	})
	nodes.SetLabel(n, edgev1.LabelBuild, r.Build)
}

func isOwn(c corev1.NodeCondition) bool { return slices.Contains(ownConditions, c.Type) }

// staleConditions reports whether a KubeEdge node has conditions that nobody updates any more.
func staleConditions(n *corev1.Node) bool {
	return nodes.IsKubeEdge(n) && !nodes.IsEdge(n) && slices.ContainsFunc(n.Status.Conditions, isOwn)
}

// SetupWithManager registers the controller.
func (r *NodeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("edge-conversion").
		For(&corev1.Node{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			n := o.(*corev1.Node)
			return switchedTo2k8sEdge(n) || switchedToKubeEdge(n) || staleConditions(n)
		}))).
		Complete(r)
}
