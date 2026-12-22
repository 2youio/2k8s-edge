package upgrade

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/controller/podcidr"
)

// needsRenewal reports whether a conversion must make a node's Node anew: a podCIDR cannot be
// changed, and one of another range is wrong for an edge node. It returns why that cannot be done.
func (x *run) needsRenewal(ctx context.Context, n *corev1.Node) (bool, string, error) {
	if x.u.Spec.ModeOrDefault() != edgev1.ModeConvert {
		return false, "", nil
	}
	why, problem, err := x.r.PodCIDRs.Misfit(ctx, n)
	x.rangeErr = err
	switch {
	case err != nil || problem != "" || why == "":
		return false, problem, err
	case !x.settings.RenewPodCIDRs:
		return false, why + "; see renew-pod-cidrs in deploy/kubeedge/README.md", nil
	case len(n.Finalizers) > 0:
		return false, fmt.Sprintf("%s, and its Node cannot be made anew while it has the finalizers %s", why, strings.Join(n.Finalizers, ", ")), nil
	}
	return true, "", nil
}

// workOrRenew starts the work on a node without pods, with a new Node if it needs one. late is true
// when what it has to wait for must have come.
func (x *run) workOrRenew(ctx context.Context, n *corev1.Node, rec nodeRecord, late bool) (bool, string) {
	renew, reason, err := x.needsRenewal(ctx, n)
	wait := ""
	switch {
	case !renew:
	case x.renewing != "": // which has its own limit
		wait = "maintenance: waits for the new Node of another node"
		if stuck := x.renewed != nil && x.failed[x.renewed.Name] != ""; !stuck {
			late = false
			if x.now.Sub(rec.Since.Time) > x.u.Spec.DrainTimeoutOrDefault()/2 { // the wait for its turn does not count
				x.setPhase(x.change(n), rec, phaseClearing)
			}
		}
	case !nodes.IsReady(n): // cloudcore may be away, which must take part
		wait = "maintenance: the node is not Ready"
	default: // refused here, not when the old Node is gone
		_, reason, err = x.r.PodCIDRs.Renew(ctx, n)
	}
	switch {
	case err != nil:
		return x.tryAgain(n, err)
	case reason != "":
		return true, reason
	case wait != "":
		return late, wait
	case !renew:
		x.work(x.change(n), rec)
	default:
		m := changeable(n)
		x.work(m, rec)
		x.renewing = nodes.Encode(m)
	}
	return false, ""
}

const (
	// renewPoll is how soon a renewal goes on.
	renewPoll = 200 * time.Millisecond
	// forgetWait is how long one pass waits for KubeEdge to forget a Node, and forgotFor how long
	// that must hold: an event of the old Node may still be on its way.
	forgetWait = 5 * time.Second
	forgotFor  = time.Second
)

// SyncKind is what KubeEdge notes about each object that a node has got, named
// <node>.<UID of the object>. The node's own Node is one of them.
var SyncKind = schema.GroupVersionKind{Group: "reliablesyncs.kubeedge.io", Version: "v1alpha1", Kind: "ClusterObjectSync"}

// renew does the next step of putting the Node of status.renewing in the place of the old one, and
// returns false once there is nothing left to do. This is done before the switch, while KubeEdge
// still runs the node: a certificate older than a deletion is refused.
func (x *run) renew(ctx context.Context) (bool, error) {
	var to corev1.Node
	if err := json.Unmarshal([]byte(x.u.Status.Renewing), &to); err != nil {
		log.FromContext(ctx).Error(err, "status.renewing")
		return false, x.endRenewal(ctx, &to)
	}
	x.renewed, x.renewing = &to, x.u.Status.Renewing
	forgotten, err := x.replace(ctx, &to)
	switch {
	case x.u.Status.Renewing == "":
		return false, err
	case err != nil:
		x.stuck = true
		x.block(&to, err)
	case !forgotten:
		x.stuck = true
		x.waitsFor(to.Name, "its old Node is deleted; the new one is made when KubeEdge's cloudcore has removed the ClusterObjectSync of the old one")
	}
	return true, nil
}

// renewalOverdue returns why a node fails whose renewal has taken all the time of its switch, or "".
// The renewal goes on: without its Node, a node would be lost.
func (x *run) renewalOverdue() string {
	if ends, ok := switchEnds(x.renewed); ok && !x.now.After(ends) {
		return ""
	}
	reason := "it has no new Node within " + x.u.Spec.NodeTimeoutOrDefault().String()
	if b, ok := x.blocked[x.renewed.Name]; ok {
		return reason + ": " + b.Reason
	}
	for _, w := range x.waits {
		if why, ok := strings.CutPrefix(w, x.renewed.Name+": "); ok {
			reason += ": " + why
		}
	}
	return reason
}

// replace does the next step of a renewal, or returns false while KubeEdge knows the old Node.
func (x *run) replace(ctx context.Context, to *corev1.Node) (bool, error) {
	var live corev1.Node
	err := x.r.Pods.Get(ctx, client.ObjectKeyFromObject(to), &live)
	same := live.UID == to.UID
	switch {
	case apierrors.IsNotFound(err): // stopped half way; edgecore fills in the rest of the status
		return x.create(ctx, to, &to.Status, to.UID)
	case err != nil:
		return true, err
	case same && (x.failed[to.Name] != "" || !x.holds(&live)): // it stays
		return true, x.endRenewal(ctx, to)
	case same && live.ResourceVersion != to.ResourceVersion: // changed meanwhile; the deadline stays
		next := changeable(&live)
		for _, k := range []string{edgev1.LabelSwitch, edgev1.LabelConversion} {
			nodes.SetLabel(next, k, to.Labels[k])
		}
		for _, k := range []string{edgev1.AnnotationUpgrade, edgev1.AnnotationConversion} {
			nodes.SetAnnotation(next, k, to.Annotations[k])
		}
		*to = *next
		st := x.u.Status
		st.Renewing = nodes.Encode(to)
		x.renewing = st.Renewing
		return true, x.writeStatus(ctx, st)
	case !same && (live.Labels[edgev1.LabelSwitch] == to.Labels[edgev1.LabelSwitch] || !nodes.IsKubeEdge(&live)):
		// Made, and not by edgecore in between: done when the cache has it.
		var seen corev1.Node
		if err := x.r.Client.Get(ctx, client.ObjectKeyFromObject(to), &seen); client.IgnoreNotFound(err) != nil {
			return true, err
		}
		if seen.UID != live.UID {
			return true, nil
		}
		return true, x.endRenewal(ctx, to)
	}
	err = x.r.Client.Delete(ctx, &live, client.Preconditions{UID: ptr.To(live.UID), ResourceVersion: ptr.To(live.ResourceVersion)})
	if client.IgnoreNotFound(err) != nil {
		return true, err
	}
	return x.create(ctx, to, &live.Status, to.UID, live.UID)
}

// forgotten waits until KubeEdge has removed its notes about old Nodes. It does so only while there
// is no Node of the name; with a new one it would end each connection of edgecore for good.
func (x *run) forgotten(ctx context.Context, name string, old []types.UID) (bool, error) {
	var err error
	known := func() bool {
		return slices.ContainsFunc(old, func(uid types.UID) bool {
			note := &unstructured.Unstructured{}
			note.SetGroupVersionKind(SyncKind)
			e := x.r.Pods.Get(ctx, client.ObjectKey{Name: name + "." + string(uid)}, note)
			if apierrors.IsNotFound(e) || meta.IsNoMatchError(e) {
				return false
			}
			err = e
			return true
		})
	}
	since := time.Now()
	for end := since.Add(forgetWait); time.Now().Before(end); {
		switch now := time.Now(); {
		case known():
			if err != nil {
				return false, err
			}
			since = now
		case now.Sub(since) >= forgotFor:
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(renewPoll):
		}
	}
	return false, nil
}

// create makes the new Node: with the status of the old one, by which it still is KubeEdge's.
func (x *run) create(ctx context.Context, to *corev1.Node, status *corev1.NodeStatus, old ...types.UID) (bool, error) {
	if ok, err := x.forgotten(ctx, to.Name, old); !ok {
		return false, err
	}
	// With a problem it gets a podCIDR later: a node must not stay without its Node.
	cidr, _, err := x.r.PodCIDRs.Renew(ctx, to)
	if err != nil {
		return true, err
	}
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: to.Name, Labels: to.Labels, Annotations: to.Annotations, OwnerReferences: to.OwnerReferences},
		Spec:       to.Spec,
		Status:     *status,
	}
	podcidr.SetNodeCIDR(n, cidr)
	if err := x.r.Client.Create(ctx, n); err != nil {
		return true, fmt.Errorf("node %s is deleted, and not made anew yet: %w", to.Name, err)
	}
	x.event(n, corev1.EventTypeNormal, "NodeRenewed", fmt.Sprintf("%s: a new Node, with podCIDR %s instead of %s", n.Name, n.Spec.PodCIDR, to.Spec.PodCIDR))
	return true, nil
}

// endRenewal ends a renewal: the next pass goes on with the node as it is.
func (x *run) endRenewal(ctx context.Context, to *corev1.Node) error {
	x.r.PodCIDRs.Release(to)
	st := x.u.Status
	st.Renewing = ""
	return x.writeStatus(ctx, st)
}
