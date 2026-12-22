package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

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

// workOrRenew starts the work on a node without pods, with a new Node if it needs one.
func (x *run) workOrRenew(ctx context.Context, n *corev1.Node, rec nodeRecord) (bool, string) {
	renew, reason, err := x.needsRenewal(ctx, n)
	if renew { // refused here, not when the old Node is gone
		_, reason, err = x.r.PodCIDRs.Renew(ctx, n)
	}
	switch {
	case err != nil:
		return x.tryAgain(err)
	case reason != "":
		return true, reason
	case !renew:
		x.work(x.change(n), rec)
	default:
		m := changeable(n)
		x.work(m, rec)
		x.renewing = nodes.Encode(m)
	}
	return false, ""
}

// renewPoll is how soon a renewal goes on: all it waits for is the cache.
const renewPoll = 200 * time.Millisecond

// renew puts the Node of status.renewing in the place of the old one. This is done before the
// switch, while KubeEdge still runs the node: a certificate older than a deletion is refused.
func (x *run) renew(ctx context.Context) (ctrl.Result, error) {
	wait := ctrl.Result{RequeueAfter: renewPoll}
	var to, live corev1.Node
	if err := json.Unmarshal([]byte(x.u.Status.Renewing), &to); err != nil {
		return wait, errors.Join(err, x.renewed(ctx, &to))
	}
	err := x.r.Pods.Get(ctx, client.ObjectKeyFromObject(&to), &live)
	same := live.UID == to.UID
	switch {
	case apierrors.IsNotFound(err): // stopped half way; edgecore fills in the rest of the status
		return wait, x.create(ctx, &to, &to.Status)
	case err != nil:
		return ctrl.Result{}, err
	case same && live.ResourceVersion != to.ResourceVersion: // changed meanwhile: from the start
		return wait, x.renewed(ctx, &to)
	case !same && (live.Labels[edgev1.LabelSwitch] == to.Labels[edgev1.LabelSwitch] || !nodes.IsKubeEdge(&live)):
		// Made, and not by edgecore in between: done when the cache has it.
		var seen corev1.Node
		if err := x.r.Client.Get(ctx, client.ObjectKeyFromObject(&to), &seen); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		if seen.UID != live.UID {
			return wait, nil
		}
		return wait, x.renewed(ctx, &to)
	}
	err = x.r.Client.Delete(ctx, &live, client.Preconditions{UID: ptr.To(live.UID), ResourceVersion: ptr.To(live.ResourceVersion)})
	if client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	return wait, x.create(ctx, &to, &live.Status)
}

// create makes the new Node: with the status of the old one, by which it still is KubeEdge's.
func (x *run) create(ctx context.Context, to *corev1.Node, status *corev1.NodeStatus) error {
	// With a problem it gets a podCIDR later: a node must not stay without its Node.
	cidr, _, err := x.r.PodCIDRs.Renew(ctx, to)
	if err != nil {
		return err
	}
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: to.Name, Labels: to.Labels, Annotations: to.Annotations, OwnerReferences: to.OwnerReferences},
		Spec:       to.Spec,
		Status:     *status,
	}
	podcidr.SetNodeCIDR(n, cidr)
	if err := x.r.Client.Create(ctx, n); err != nil {
		return fmt.Errorf("node %s is deleted, and not made anew yet: %w", to.Name, err)
	}
	x.event(n, corev1.EventTypeNormal, "NodeRenewed", fmt.Sprintf("%s: a new Node, with podCIDR %s instead of %s", n.Name, n.Spec.PodCIDR, to.Spec.PodCIDR))
	return nil
}

// renewed ends a renewal: the next pass goes on with the node as it is.
func (x *run) renewed(ctx context.Context, to *corev1.Node) error {
	x.r.PodCIDRs.Release(to)
	st := x.u.Status
	st.Renewing = ""
	return x.writeStatus(ctx, st)
}
