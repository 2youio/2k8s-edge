// Package upgrade is 2k8s-hub's EdgeNodeUpgrade controller: it walks the groups of an
// upgrade, cordons and drains each node, sets its target versions, waits for the node
// agent to report them, and uncordons the node, keeping the rules of edge-node/node-upgrade.
package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

const (
	phaseDraining  = "Draining"
	phaseUpgrading = "Upgrading"

	// PodNodeNameIndex indexes Pods by spec.nodeName.
	PodNodeNameIndex = "spec.nodeName"
)

// nodeRecord is the value of AnnotationUpgrade on a node an upgrade is working on.
type nodeRecord struct {
	Upgrade string      `json:"upgrade"`
	UID     types.UID   `json:"uid"`
	Phase   string      `json:"phase"`
	Since   metav1.Time `json:"since"`
	// Cordoned is true when the cordon is this upgrade's to undo.
	Cordoned bool `json:"cordoned,omitempty"`
}

func readRecord(n *corev1.Node) *nodeRecord {
	s, ok := n.Annotations[edgev1.AnnotationUpgrade]
	if !ok {
		return nil
	}
	var r nodeRecord
	if json.Unmarshal([]byte(s), &r) != nil {
		return nil
	}
	return &r
}

// Evictor evicts a pod; a PodDisruptionBudget refusal is an error.
type Evictor interface {
	Evict(ctx context.Context, pod *corev1.Pod) error
}

// ClientEvictor evicts through the pods/eviction subresource.
type ClientEvictor struct{ Client client.Client }

// Evict implements Evictor.
func (e ClientEvictor) Evict(ctx context.Context, pod *corev1.Pod) error {
	return e.Client.SubResource("eviction").Create(ctx, pod, &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace},
	})
}

// Reconciler reconciles EdgeNodeUpgrades.
type Reconciler struct {
	Client   client.Client
	Clock    clock.PassiveClock
	Tunnels  nodes.Tunnels
	Evictor  Evictor
	Recorder nodes.Recorder
	// Poll is the requeue interval while nodes are in progress; PendingPoll while only pending ones are left.
	Poll, PendingPoll time.Duration
}

// CordonValue is the 2you.io/upgrade-cordon value of an upgrade.
func CordonValue(u *edgev1.EdgeNodeUpgrade) string { return "EdgeNodeUpgrade/" + u.Name }

// Reconcile implements reconcile.Reconciler.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var u edgev1.EdgeNodeUpgrade
	if err := r.Client.Get(ctx, req.NamespacedName, &u); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if meta.IsStatusConditionTrue(u.Status.Conditions, edgev1.UpgradeInvalid) {
		return ctrl.Result{}, nil
	}
	var all edgev1.EdgeNodeUpgradeList
	if err := r.Client.List(ctx, &all); err != nil {
		return ctrl.Result{}, err
	}
	var edge corev1.NodeList
	if err := r.Client.List(ctx, &edge, nodes.EdgeSelector); err != nil {
		return ctrl.Result{}, err
	}
	run := &run{r: r, u: &u, all: all.Items, now: r.Clock.Now(), patches: map[string]*patch{}}
	return run.do(ctx, edge.Items)
}

type patch struct{ orig, mod *corev1.Node }

// run is one pass over an upgrade.
type run struct {
	r       *Reconciler
	u       *edgev1.EdgeNodeUpgrade
	all     []edgev1.EdgeNodeUpgrade
	now     time.Time
	failed  map[string]string
	pending map[string]bool
	patches map[string]*patch
	errs    []error
	// complete is true once the upgrade has completed: only its pending nodes may still start.
	complete bool
	// retry is false when a completed upgrade is stopped or a newer one took over.
	retry bool
}

func (x *run) do(ctx context.Context, edge []corev1.Node) (ctrl.Result, error) {
	u := x.u
	groups, inv := parseGroups(u.Spec.Groups)
	if inv != nil {
		return ctrl.Result{}, x.refuse(ctx, inv.reason, inv.message)
	}
	targets, missing, err := x.selectNodes(ctx, edge)
	if err != nil {
		return ctrl.Result{}, err
	}
	x.complete = meta.IsStatusConditionTrue(u.Status.Conditions, edgev1.UpgradeComplete)
	x.retry = !x.complete || (len(u.Status.Pending) > 0 && !u.Spec.Stop && !x.superseded())
	if !x.retry && !slices.ContainsFunc(targets, x.holds) {
		return ctrl.Result{}, nil
	}
	if meta.FindStatusCondition(u.Status.Conditions, edgev1.UpgradeComplete) == nil {
		if o := x.conflict(edge); o != nil {
			return ctrl.Result{}, x.refuse(ctx, edgev1.ReasonConflict,
				fmt.Sprintf("its nodes overlap those of the active EdgeNodeUpgrade %s", o.Name))
		}
	}
	partition(groups, targets)

	x.failed = map[string]string{}
	for _, f := range u.Status.Failed {
		x.failed[f.Node] = f.Reason
	}
	for n, reason := range missing {
		x.failed[n] = reason
	}
	x.pending = map[string]bool{}

	st := edgev1.EdgeNodeUpgradeStatus{ObservedGeneration: u.Generation, Nodes: int32(len(targets) + len(missing))}
	waiting := 0
	for _, g := range groups {
		gs, inProgress, w := x.walkGroup(ctx, g)
		st.Groups = append(st.Groups, gs)
		st.Upgraded += gs.Upgraded
		st.InProgress += int32(inProgress)
		waiting += w
	}
	for n := range x.pending {
		st.Pending = append(st.Pending, n)
	}
	sort.Strings(st.Pending)
	for n, reason := range x.failed {
		st.Failed = append(st.Failed, edgev1.NodeFailure{Node: n, Reason: reason})
	}
	sort.Slice(st.Failed, func(i, j int) bool { return st.Failed[i].Node < st.Failed[j].Node })

	// Complete stays True while pending nodes are retried: waiters have already read it.
	complete := x.complete || (st.InProgress == 0 && waiting == 0)
	cond := metav1.Condition{Type: edgev1.UpgradeComplete, Status: metav1.ConditionFalse,
		Reason: edgev1.ReasonInProgress, ObservedGeneration: u.Generation,
		Message: fmt.Sprintf("%d of %d nodes upgraded, %d in progress", st.Upgraded, st.Nodes, st.InProgress)}
	if complete {
		cond.Status = metav1.ConditionTrue
		switch {
		case u.Spec.Stop:
			cond.Reason = edgev1.ReasonStopped
		case len(st.Failed) > 0:
			cond.Reason = edgev1.ReasonNodesFailed
		case len(st.Pending) > 0:
			cond.Reason = edgev1.ReasonNodesPending
		default:
			cond.Reason = edgev1.ReasonSucceeded
		}
		cond.Message = fmt.Sprintf("%d of %d nodes upgraded, %d failed, %d pending",
			st.Upgraded, st.Nodes, len(st.Failed), len(st.Pending))
	}
	st.Conditions = append([]metav1.Condition(nil), u.Status.Conditions...)
	meta.SetStatusCondition(&st.Conditions, cond)

	if err := x.writeStatus(ctx, st); err != nil {
		return ctrl.Result{}, err
	}
	x.applyPatches(ctx)
	if err := errors.Join(x.errs...); err != nil {
		return ctrl.Result{}, err
	}
	switch {
	case !complete || st.InProgress > 0:
		return ctrl.Result{RequeueAfter: x.r.Poll}, nil
	case len(st.Pending) > 0 && !u.Spec.Stop:
		return ctrl.Result{RequeueAfter: x.r.PendingPoll}, nil
	}
	return ctrl.Result{}, nil
}

// walkGroup advances the group's nodes in progress and starts new ones up to its concurrency.
// It returns the group status, the nodes in progress and those left to start.
func (x *run) walkGroup(ctx context.Context, g *group) (edgev1.GroupStatus, int, int) {
	u := x.u
	gs := edgev1.GroupStatus{Selector: g.selector, Nodes: int32(len(g.nodes))}
	if g.index < len(u.Status.Groups) {
		gs.StoppedBy = u.Status.Groups[g.index].StoppedBy
	}
	fail := func(n *corev1.Node, reason string) {
		reason = truncate(reason)
		x.failed[n.Name] = reason
		if gs.StoppedBy == "" {
			gs.StoppedBy = n.Name
		}
		x.r.Recorder.Eventf(u, corev1.EventTypeWarning, "NodeFailed", "%s: %s", n.Name, reason)
	}
	inProgress := 0
	var candidates []*corev1.Node
	for _, n := range g.nodes {
		rec := readRecord(n)
		ours := x.holds(n)
		switch {
		case ours && x.failed[n.Name] != "":
			x.finish(n, rec, false)
		case ours:
			done, reason := x.advance(ctx, n, rec)
			switch {
			case !done:
				inProgress++
			case reason == "":
				gs.Upgraded++
			default:
				fail(n, reason)
			}
		case x.failed[n.Name] != "":
		case x.reportsTarget(n) && !x.busy(n) && (nodes.IsReady(n) || n.Labels[edgev1.LabelBuild] == u.Spec.Build):
			x.adopt(n)
			gs.Upgraded++
		case !x.complete || slices.Contains(u.Status.Pending, n.Name):
			candidates = append(candidates, n)
		}
	}

	waiting := 0
	for _, n := range candidates {
		tunnel := x.r.Tunnels.HasTunnel(n.Name)
		switch {
		case gs.StoppedBy != "":
			x.failed[n.Name] = fmt.Sprintf("not upgraded: %s failed in its group", gs.StoppedBy)
		case !x.retry, !tunnel:
			x.pending[n.Name] = true
		case u.Spec.Stop:
			x.failed[n.Name] = "not upgraded: the upgrade was stopped"
		case inProgress >= g.concurrency, x.busy(n):
			if x.complete {
				x.pending[n.Name] = true
			} else {
				waiting++
			}
		default:
			reason, err := x.start(ctx, n)
			switch {
			case err != nil:
				x.errs = append(x.errs, fmt.Errorf("node %s: %w", n.Name, err))
				waiting++
			case reason != "":
				fail(n, reason)
			default:
				inProgress++
			}
		}
	}
	return gs, inProgress, waiting
}

// start cordons a node and begins its drain, or, when it is not Ready, sets its target at once.
// It returns a failure reason when the node cannot be upgraded.
func (x *run) start(ctx context.Context, n *corev1.Node) (string, error) {
	ready := nodes.IsReady(n)
	if ready && !killedCordon(n) {
		// With a killed run's cordon, the drain fails the node instead, and undoes the cordon.
		pods, err := x.podsOn(ctx, n.Name)
		if err != nil {
			return "", err
		}
		if p := unowned(pods); p != nil {
			return noController(p), nil
		}
	}
	m := x.mutable(n)
	rec := nodeRecord{Upgrade: x.u.Name, UID: x.u.UID, Phase: phaseDraining, Since: metav1.NewTime(x.now)}
	if !n.Spec.Unschedulable || killedCordon(n) {
		m.Spec.Unschedulable = true
		m.Annotations[edgev1.AnnotationUpgradeCordon] = CordonValue(x.u)
		rec.Cordoned = true
	}
	if !ready {
		rec.Phase = phaseUpgrading
		x.setTarget(m)
	}
	m.Annotations[edgev1.AnnotationUpgrade] = nodes.Encode(rec)
	x.r.Recorder.Eventf(x.u, corev1.EventTypeNormal, "NodeStarted", "%s: %s", n.Name, strings.ToLower(rec.Phase))
	return "", nil
}

// killedCordon reports whether a node starting its upgrade is cordoned by an earlier upgrade.
func killedCordon(n *corev1.Node) bool {
	return n.Spec.Unschedulable && n.Annotations[edgev1.AnnotationUpgradeCordon] != ""
}

func noController(p *corev1.Pod) string {
	return fmt.Sprintf("drain: pod %s/%s has no controller", p.Namespace, p.Name)
}

// adopt counts in a node that already runs the target: it gets the build label, and what
// a killed upgrade left on it is undone.
func (x *run) adopt(n *corev1.Node) {
	m := x.mutable(n)
	m.Labels[edgev1.LabelBuild] = x.u.Spec.Build
	if killedCordon(n) {
		m.Spec.Unschedulable = false
		delete(m.Annotations, edgev1.AnnotationUpgradeCordon)
	}
	delete(m.Annotations, edgev1.AnnotationUpgrade)
}

// advance moves a node in progress on. It returns done and, on failure, the reason.
func (x *run) advance(ctx context.Context, n *corev1.Node, rec *nodeRecord) (bool, string) {
	spec := &x.u.Spec
	switch rec.Phase {
	case phaseDraining:
		if spec.Stop {
			return x.end(n, rec, "not upgraded: the upgrade was stopped while the node was draining")
		}
		pods, err := x.podsOn(ctx, n.Name)
		if err != nil {
			x.errs = append(x.errs, fmt.Errorf("node %s: %w", n.Name, err))
			return false, ""
		}
		if p := unowned(pods); p != nil {
			return x.end(n, rec, noController(p))
		}
		left := evictable(pods)
		if len(left) == 0 {
			m := x.mutable(n)
			rec.Phase, rec.Since = phaseUpgrading, metav1.NewTime(x.now)
			m.Annotations[edgev1.AnnotationUpgrade] = nodes.Encode(rec)
			x.setTarget(m)
			return false, ""
		}
		if timeout := spec.DrainTimeoutOrDefault().Duration; x.now.Sub(rec.Since.Time) > timeout {
			names := make([]string, len(left))
			for i, p := range left {
				names[i] = p.Namespace + "/" + p.Name
			}
			return x.end(n, rec, fmt.Sprintf("drain: pods left after %s: %s", timeout, strings.Join(names, ", ")))
		}
		for _, p := range left {
			if p.DeletionTimestamp != nil {
				continue
			}
			if err := x.r.Evictor.Evict(ctx, p); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsTooManyRequests(err) {
				log.FromContext(ctx).Info("eviction failed", "pod", client.ObjectKeyFromObject(p), "err", err)
			}
		}
		return false, ""
	default:
		if x.reportsTarget(n) && nodes.IsReady(n) {
			return x.end(n, rec, "")
		}
		if failedTarget(n) == x.target() {
			msg := "the node agent failed"
			if c := nodes.Condition(n, edgev1.ConditionEdgeSoftwareCurrent); c != nil {
				msg = fmt.Sprintf("the node agent failed: %s: %s", c.Reason, c.Message)
			}
			return x.end(n, rec, msg)
		}
		if timeout := spec.NodeTimeoutOrDefault().Duration; x.now.Sub(rec.Since.Time) > timeout {
			msg := fmt.Sprintf("not Ready on kubelet %s and 2k8s-kube-api %s within %s",
				spec.Versions.Kubelet, spec.Versions.KubeAPI, timeout)
			if c := nodes.Condition(n, edgev1.ConditionEdgeSoftwareCurrent); c != nil && c.Status == corev1.ConditionFalse {
				msg += fmt.Sprintf("; the node agent says %s: %s", c.Reason, c.Message)
			}
			return x.end(n, rec, msg)
		}
		return false, ""
	}
}

// end finishes a node with a failure reason, or with success when reason is empty.
func (x *run) end(n *corev1.Node, rec *nodeRecord, reason string) (bool, string) {
	x.finish(n, rec, reason == "")
	if reason == "" {
		x.r.Recorder.Eventf(x.u, corev1.EventTypeNormal, "NodeUpgraded", "%s", n.Name)
	}
	return true, reason
}

// finish labels an upgraded node or reverts a failed node's target, then undoes the
// upgrade's cordon unless someone else changed it, and drops the upgrade's record.
func (x *run) finish(n *corev1.Node, rec *nodeRecord, ok bool) {
	m := x.mutable(n)
	switch {
	case ok:
		m.Labels[edgev1.LabelBuild] = x.u.Spec.Build
	case rec.Phase == phaseUpgrading:
		if v, found := nodes.Reported(n); found {
			m.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(edgev1.Target{Build: n.Labels[edgev1.LabelBuild], Versions: v})
		} else {
			delete(m.Annotations, edgev1.AnnotationTargetVersion)
		}
	}
	if rec.Cordoned {
		if m.Annotations[edgev1.AnnotationUpgradeCordon] == CordonValue(x.u) {
			m.Spec.Unschedulable = false
			delete(m.Annotations, edgev1.AnnotationUpgradeCordon)
		} else {
			x.r.Recorder.Eventf(x.u, corev1.EventTypeWarning, "CordonChanged",
				"%s left as it is: its %s is not %s", n.Name, edgev1.AnnotationUpgradeCordon, CordonValue(x.u))
		}
	}
	delete(m.Annotations, edgev1.AnnotationUpgrade)
}

func (x *run) target() edgev1.Target {
	return edgev1.Target{Build: x.u.Spec.Build, Versions: x.u.Spec.Versions}
}

func (x *run) setTarget(m *corev1.Node) {
	m.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(x.target())
	delete(m.Annotations, edgev1.AnnotationFailedTarget)
}

func failedTarget(n *corev1.Node) edgev1.Target {
	var t edgev1.Target
	_ = json.Unmarshal([]byte(n.Annotations[edgev1.AnnotationFailedTarget]), &t)
	return t
}

func (x *run) reportsTarget(n *corev1.Node) bool {
	v, ok := nodes.Reported(n)
	return ok && v == x.u.Spec.Versions
}

// holds reports whether the upgrade is working on the node.
func (x *run) holds(n *corev1.Node) bool {
	rec := readRecord(n)
	return rec != nil && rec.UID == x.u.UID
}

// busy reports whether another existing upgrade holds the node.
func (x *run) busy(n *corev1.Node) bool {
	rec := readRecord(n)
	if rec == nil || rec.UID == x.u.UID {
		return false
	}
	for i := range x.all {
		if x.all[i].UID == rec.UID {
			return true
		}
	}
	return false
}

// superseded reports whether a newer upgrade that was not refused exists.
func (x *run) superseded() bool {
	for i := range x.all {
		o := &x.all[i]
		if o.UID != x.u.UID && older(x.u, o) && !meta.IsStatusConditionTrue(o.Status.Conditions, edgev1.UpgradeInvalid) {
			return true
		}
	}
	return false
}

// conflict returns an older active upgrade that shares a node with this one.
func (x *run) conflict(edge []corev1.Node) *edgev1.EdgeNodeUpgrade {
	mine := nodeSet(x.u, edge)
	for i := range x.all {
		o := &x.all[i]
		if o.UID == x.u.UID || !older(o, x.u) ||
			meta.IsStatusConditionTrue(o.Status.Conditions, edgev1.UpgradeInvalid) ||
			meta.IsStatusConditionTrue(o.Status.Conditions, edgev1.UpgradeComplete) {
			continue
		}
		for n := range nodeSet(o, edge) {
			if mine[n] {
				return o
			}
		}
	}
	return nil
}

func older(a, b *edgev1.EdgeNodeUpgrade) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	return a.Name < b.Name
}

// nodeSet returns the names of the edge nodes an upgrade covers.
func nodeSet(u *edgev1.EdgeNodeUpgrade, edge []corev1.Node) map[string]bool {
	set := map[string]bool{}
	if len(u.Spec.Nodes) > 0 {
		for _, n := range u.Spec.Nodes {
			set[n] = true
		}
		return set
	}
	for i := range edge {
		set[edge[i].Name] = true
	}
	return set
}

// selectNodes returns the edge nodes the upgrade covers and, for named nodes it cannot
// upgrade, the reason.
func (x *run) selectNodes(ctx context.Context, edge []corev1.Node) ([]*corev1.Node, map[string]string, error) {
	byName := map[string]*corev1.Node{}
	for i := range edge {
		byName[edge[i].Name] = &edge[i]
	}
	if len(x.u.Spec.Nodes) == 0 {
		out := make([]*corev1.Node, 0, len(edge))
		for i := range edge {
			out = append(out, &edge[i])
		}
		return out, nil, nil
	}
	var out []*corev1.Node
	missing := map[string]string{}
	for _, name := range x.u.Spec.Nodes {
		if n, ok := byName[name]; ok {
			out = append(out, n)
			continue
		}
		if slices.ContainsFunc(x.u.Status.Failed, func(f edgev1.NodeFailure) bool { return f.Node == name }) {
			continue
		}
		var n corev1.Node
		err := x.r.Client.Get(ctx, client.ObjectKey{Name: name}, &n)
		switch {
		case apierrors.IsNotFound(err):
			missing[name] = "node not found"
		case err != nil:
			return nil, nil, err
		default:
			missing[name] = "not a 2k8s-edge node"
		}
	}
	return out, missing, nil
}

func (x *run) podsOn(ctx context.Context, node string) ([]corev1.Pod, error) {
	var pods corev1.PodList
	if err := x.r.Client.List(ctx, &pods, client.MatchingFields{PodNodeNameIndex: node}); err != nil {
		return nil, err
	}
	return pods.Items, nil
}

// unowned returns a pod on the node that no controller owns and a drain would lose.
func unowned(pods []corev1.Pod) *corev1.Pod {
	for i := range pods {
		p := &pods[i]
		if skipDrain(p) {
			continue
		}
		if metav1.GetControllerOf(p) == nil {
			return p
		}
	}
	return nil
}

// evictable returns the pods a drain evicts: not DaemonSet, mirror or finished pods.
func evictable(pods []corev1.Pod) []*corev1.Pod {
	var out []*corev1.Pod
	for i := range pods {
		p := &pods[i]
		if c := metav1.GetControllerOf(p); skipDrain(p) || (c != nil && c.Kind == "DaemonSet") {
			continue
		}
		out = append(out, p)
	}
	return out
}

func skipDrain(p *corev1.Pod) bool {
	_, mirror := p.Annotations[corev1.MirrorPodAnnotationKey]
	return mirror || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
}

func (x *run) mutable(n *corev1.Node) *corev1.Node {
	if p, ok := x.patches[n.Name]; ok {
		return p.mod
	}
	m := n.DeepCopy()
	if m.Labels == nil {
		m.Labels = map[string]string{}
	}
	if m.Annotations == nil {
		m.Annotations = map[string]string{}
	}
	x.patches[n.Name] = &patch{orig: n, mod: m}
	return m
}

func (x *run) applyPatches(ctx context.Context) {
	for _, p := range x.patches {
		if equality.Semantic.DeepEqual(p.orig, p.mod) {
			continue
		}
		err := x.r.Client.Patch(ctx, p.mod, client.MergeFromWithOptions(p.orig, client.MergeFromWithOptimisticLock{}))
		if err != nil {
			x.errs = append(x.errs, fmt.Errorf("node %s: %w", p.mod.Name, err))
		}
	}
}

// truncate keeps a reason within the schema's 1024 characters.
func truncate(s string) string {
	if r := []rune(s); len(r) > 1024 {
		return string(r[:1021]) + "..."
	}
	return s
}

func (x *run) writeStatus(ctx context.Context, st edgev1.EdgeNodeUpgradeStatus) error {
	if equality.Semantic.DeepEqual(x.u.Status, st) {
		return nil
	}
	x.u.Status = st
	return x.r.Client.Status().Update(ctx, x.u)
}

func (x *run) refuse(ctx context.Context, reason, msg string) error {
	meta.SetStatusCondition(&x.u.Status.Conditions, metav1.Condition{Type: edgev1.UpgradeInvalid,
		Status: metav1.ConditionTrue, Reason: reason, Message: msg, ObservedGeneration: x.u.Generation})
	x.u.Status.ObservedGeneration = x.u.Generation
	x.r.Recorder.Eventf(x.u, corev1.EventTypeWarning, reason, "%s", msg)
	return x.r.Client.Status().Update(ctx, x.u)
}
