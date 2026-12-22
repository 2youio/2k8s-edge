// Package upgrade is 2k8s-hub's EdgeNodeUpgrade controller: it walks the groups of an upgrade,
// cordons and drains each node, gives it its target versions, or switches it between KubeEdge
// and 2k8s-edge, and uncordons it, keeping the rules of the specs node-lifecycle and kubeedge-upgrade.
package upgrade

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/convert"
	"github.com/2youio/2k8s-edge/internal/controller/hoststep"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/controller/podcidr"
)

const (
	phaseDraining  = "Draining"
	phaseClearing  = "Clearing" // with maintenance only, as are the last two
	phaseStepping  = "HostStep"
	phaseUpgrading = "Upgrading"
	phaseSwitching = "Switching"
	phaseReturning = "Returning"
	phaseSettling  = "Settling"

	eventAction = "Upgrade"

	// soon is when to look again at a node that has just been changed.
	soon = time.Second
)

// nodeRecord is the value of AnnotationUpgrade on a node an upgrade is working on.
type nodeRecord struct {
	Upgrade string      `json:"upgrade"`
	UID     types.UID   `json:"uid"`
	Phase   string      `json:"phase"`
	Since   metav1.Time `json:"since"`
	// Cordoned is true when the cordon is this upgrade's to undo.
	Cordoned bool `json:"cordoned,omitempty"`
	// Previous is what the node ran before its target was set.
	Previous *edgev1.Versions `json:"previous,omitempty"`
	// Group is the index of the group that the node started in.
	Group *int `json:"group,omitempty"`
	// Job is true once the Job that switches the node, or runs its host step, has been made.
	Job bool `json:"job,omitempty"`
}

// readRecord returns the record on a node; its UID is empty when there is none.
func readRecord(n *corev1.Node) nodeRecord {
	r, _ := nodes.Decode[nodeRecord](n, edgev1.AnnotationUpgrade)
	return r
}

// Reconciler reconciles EdgeNodeUpgrades.
type Reconciler struct {
	Client client.Client
	// Pods lists the pods of one node, and gets a Node that is made anew. It should read from the
	// apiserver: a cache would hold every pod of the cluster for the few nodes that drain.
	Pods     client.Reader
	Clock    clock.PassiveClock
	Tunnels  nodes.Tunnels
	Recorder events.EventRecorder
	// Convert switches nodes between KubeEdge and 2k8s-edge; nil on a cluster without KubeEdge.
	Convert *convert.Jobs
	// HostStep runs the step of the cluster's owner on the hosts.
	HostStep *hoststep.Jobs
	// PodCIDRs gives converted nodes a podCIDR of 2k8s-hub's ranges.
	PodCIDRs *podcidr.Allocator
	// MaintenanceTaint is the key of the taint for maintenance; default edgev1.TaintMaintenance.
	MaintenanceTaint string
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
	if u.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	if isTrue(&u, edgev1.UpgradeInvalid) {
		return ctrl.Result{}, (&run{r: r, u: &u}).observe(ctx)
	}
	// Both lists are only read: nodes are copied before a change, see change.
	var all edgev1.EdgeNodeUpgradeList
	if err := r.Client.List(ctx, &all, client.UnsafeDisableDeepCopy); err != nil {
		return ctrl.Result{}, err
	}
	var list corev1.NodeList
	if err := r.Client.List(ctx, &list, client.UnsafeDisableDeepCopy); err != nil {
		return ctrl.Result{}, err
	}
	x := &run{r: r, u: &u, now: r.Clock.Now(), taint: maintenance(cmp.Or(r.MaintenanceTaint, edgev1.TaintMaintenance)), complete: isTrue(&u, edgev1.UpgradeComplete),
		pending: sets.New[string](), wasPending: sets.New(u.Status.Pending...), failed: map[string]string{}, blocked: map[string]edgev1.BlockedNode{}}
	for _, f := range u.Status.Failed {
		x.failed[f.Node] = f.Reason
	}
	if u.Status.Renewing != "" {
		if going, err := x.renew(ctx); !going || err != nil {
			return ctrl.Result{RequeueAfter: renewPoll}, err
		}
		// Its Node may be missing, or be another than the cache shows.
		list.Items = slices.DeleteFunc(slices.Clone(list.Items), func(n corev1.Node) bool { return n.Name == x.renewed.Name })
		list.Items = append(list.Items, *x.renewed)
	}
	return x.do(ctx, list.Items, all.Items)
}

func isTrue(u *edgev1.EdgeNodeUpgrade, condition string) bool {
	return meta.IsStatusConditionTrue(u.Status.Conditions, condition)
}

// run is one pass over an upgrade.
type run struct {
	r   *Reconciler
	u   *edgev1.EdgeNodeUpgrade
	now time.Time
	// taint keeps DaemonSets off the nodes that are worked on.
	taint maintenance
	// settings are those of a conversion or a revert.
	settings *convert.Settings
	// settingsErr is why they cannot be read. Only the nodes that need them wait.
	settingsErr error
	// step is the PodTemplate of the host step, nil if stepErr is why it cannot be used now.
	step    *corev1.PodTemplate
	stepErr error
	// others are the UIDs of the other upgrades: a node with the record of one is left to it.
	others sets.Set[types.UID]
	// complete is true once the upgrade has completed: only the nodes in retry may still start,
	// those left pending that no newer upgrade covers.
	complete   bool
	wasPending sets.Set[string]
	retry      sets.Set[string]

	failed  map[string]string
	pending sets.Set[string]
	// waits say what nodes in progress wait for.
	waits []string
	// waiting is true when a node is left to start.
	waiting bool
	changes []change
	// blocked are the nodes that an error keeps from going on, in this pass.
	blocked map[string]edgev1.BlockedNode
	// renewing is status.renewing: one node at a time. renewed is that node, if a pass before began.
	renewing string
	renewed  *corev1.Node
	// stuck is true if the renewal has to wait, conflicted if a Node had changed before it was written.
	stuck, conflicted bool
	// rangeErr is why the range of a podCIDR is not known; it is the same for other nodes.
	rangeErr error
}

// change is a node with the changes this pass makes to it.
type change struct{ from, to *corev1.Node }

func (x *run) do(ctx context.Context, list []corev1.Node, all []edgev1.EdgeNodeUpgrade) (ctrl.Result, error) {
	u := x.u
	groups, invalid := parseGroups(&u.Spec)
	if invalid != nil {
		return ctrl.Result{}, x.refuse(ctx, invalid.reason, invalid.message)
	}
	if !started(u) {
		if o := conflict(u, list, all); o != nil {
			return ctrl.Result{}, x.refuse(ctx, edgev1.ReasonConflict,
				fmt.Sprintf("its nodes overlap those of the active EdgeNodeUpgrade %s", o.Name))
		}
	}
	x.compareWith(all, list)
	if x.complete && x.renewed == nil && x.retry.Len() == 0 && !slices.ContainsFunc(list, func(n corev1.Node) bool { return x.holds(&n) }) {
		return ctrl.Result{}, x.observe(ctx)
	}
	if u.Spec.ModeOrDefault() != edgev1.ModeUpgrade {
		switch reason, err := x.readSettings(ctx); {
		case err == nil:
		case started(u):
			x.settingsErr = err
			x.waits = append(x.waits, truncate(err.Error()))
			if reason == "" { // it may pass
				log.FromContext(ctx).Error(err, "settings of the conversion")
			} else if !x.complete {
				x.event(nil, corev1.EventTypeWarning, reason, err.Error())
			}
		case reason != "":
			return ctrl.Result{}, x.refuse(ctx, reason, err.Error())
		default:
			return ctrl.Result{}, err
		}
	}
	if u.Spec.HostStep != nil {
		if x.step, x.stepErr = x.r.HostStep.Template(ctx, u.Spec.HostStep.Revision); x.stepErr != nil {
			switch invalid := hoststep.IsInvalid(x.stepErr); {
			case invalid && !started(u):
				return ctrl.Result{}, x.refuse(ctx, edgev1.ReasonNotConfigured, x.stepErr.Error())
			case !started(u):
				return ctrl.Result{}, x.stepErr
			case !invalid: // it may pass
				log.FromContext(ctx).Error(x.stepErr, "PodTemplate of the host step")
			}
			x.waits = append(x.waits, truncate(x.stepErr.Error()))
		}
	}
	targets, total := x.selectNodes(list)
	partition(groups, targets, u)

	st := edgev1.EdgeNodeUpgradeStatus{ObservedGeneration: u.Generation, Nodes: int32(total),
		Conditions: slices.Clone(u.Status.Conditions)}
	for i, g := range groups {
		stoppedBy := ""
		if i < len(u.Status.Groups) {
			stoppedBy = u.Status.Groups[i].StoppedBy
		}
		gs, inProgress := x.walkGroup(ctx, g, stoppedBy)
		st.Groups = append(st.Groups, gs)
		st.Upgraded += gs.Upgraded
		st.InProgress += inProgress
	}
	st.Pending = sets.List(x.pending.Difference(sets.KeySet(x.failed)))
	for n, reason := range x.failed {
		st.Failed = append(st.Failed, edgev1.NodeFailure{Node: n, Reason: reason})
	}
	slices.SortFunc(st.Failed, func(a, b edgev1.NodeFailure) int { return strings.Compare(a.Node, b.Node) })
	// Complete stays True while pending nodes are retried: waiters have already read it. It becomes so
	// only when the Nodes are written, and while one is made anew this object must not be deleted.
	idle := st.InProgress == 0 && !x.waiting && x.renewing == ""
	complete := x.complete || idle && len(x.changes) == 0
	setComplete := func() {
		st.Blocked = slices.SortedFunc(maps.Values(x.blocked), func(a, b edgev1.BlockedNode) int { return strings.Compare(a.Node, b.Node) })
		waits := slices.Clone(x.waits)
		for _, b := range st.Blocked {
			waits = append(waits, truncate(b.Node+": "+b.Reason))
		}
		st.Conditions = slices.Clone(st.Conditions)
		meta.SetStatusCondition(&st.Conditions, completeCondition(u, &st, complete, waits))
	}

	// The status goes first: a failure must not be lost once the node no longer shows it.
	st.Renewing = x.renewing
	for _, c := range x.changes { // what could not be written before may fail again
		if b, ok := x.blockedBefore(c.from); ok {
			x.blocked[b.Node] = b
		}
	}
	setComplete()
	if err := x.writeStatus(ctx, st); err != nil {
		return ctrl.Result{}, err
	}
	x.writeNodes(ctx)
	complete = x.complete || idle && !slices.ContainsFunc(st.Blocked, func(b edgev1.BlockedNode) bool { return x.failed[b.Node] == "" })
	setComplete()
	if err := x.writeStatus(ctx, st); err != nil {
		return ctrl.Result{}, err
	}
	for _, b := range st.Blocked {
		log.FromContext(ctx).Info("cannot go on with a node", "node", b.Node, "reason", b.Reason, "since", b.Since)
	}
	switch {
	case x.renewing != "" && x.renewed == nil:
		return ctrl.Result{RequeueAfter: renewPoll}, nil
	case x.stuck && st.InProgress == 0 && !x.waiting: // its node has failed
		return ctrl.Result{RequeueAfter: x.r.PendingPoll}, nil
	case x.conflicted, x.renewed != nil && !x.stuck:
		return ctrl.Result{RequeueAfter: min(soon, x.r.Poll)}, nil
	case (!complete || st.InProgress > 0) && len(x.changes) > 0 && len(st.Blocked) == 0:
		return ctrl.Result{RequeueAfter: min(soon, x.r.Poll)}, nil
	case !complete || st.InProgress > 0:
		return ctrl.Result{RequeueAfter: x.r.Poll}, nil
	case len(st.Blocked) > 0, len(st.Pending) > 0 && !u.Spec.Stop:
		return ctrl.Result{RequeueAfter: x.r.PendingPoll}, nil
	}
	return ctrl.Result{}, nil
}

// blockedBefore returns what has kept a node from going on until this pass, since its phase began.
func (x *run) blockedBefore(n *corev1.Node) (edgev1.BlockedNode, bool) {
	i := slices.IndexFunc(x.u.Status.Blocked, func(b edgev1.BlockedNode) bool { return b.Node == n.Name })
	if i < 0 {
		return edgev1.BlockedNode{}, false
	}
	b, rec := x.u.Status.Blocked[i], readRecord(n)
	return b, rec.UID != x.u.UID || !b.Since.Before(&rec.Since)
}

// block notes an error that keeps a node from going on, and says nothing about the node itself.
func (x *run) block(n *corev1.Node, err error) {
	b := edgev1.BlockedNode{Node: n.Name, Reason: truncate(err.Error()), Since: metav1.NewTime(x.now.Truncate(time.Second))}
	if before, ok := x.blockedBefore(n); ok {
		b.Since = before.Since
	}
	// While its host may change sides, a node does not fail.
	b.TimedOut = x.now.Sub(b.Since.Time) > x.u.Spec.NodeTimeoutOrDefault() && !undecided(n, x.now)
	x.blocked[n.Name] = b
}

// notPossible starts the failure of a node that was blocked for too long.
const notPossible = "not possible for "

// overdue returns why a node that has been blocked for too long fails, or "".
func (x *run) overdue(n *corev1.Node) string {
	if b, ok := x.blockedBefore(n); ok && b.TimedOut {
		return notPossible + x.u.Spec.NodeTimeoutOrDefault().String() + ": " + b.Reason
	}
	return ""
}

// because adds the last error about a node to a reason.
func (x *run) because(n *corev1.Node) string {
	if b, ok := x.blockedBefore(n); ok {
		return ": " + b.Reason
	}
	return ""
}

// waitsFor notes what a node in progress waits for, for the message of Complete.
func (x *run) waitsFor(node, what string) {
	if what != "" {
		x.waits = append(x.waits, node+": "+truncate(what))
	}
}

func completeCondition(u *edgev1.EdgeNodeUpgrade, st *edgev1.EdgeNodeUpgradeStatus, complete bool, waits []string) metav1.Condition {
	c := metav1.Condition{Type: edgev1.UpgradeComplete, Status: metav1.ConditionTrue, ObservedGeneration: u.Generation,
		Message: fmt.Sprintf("%d of %d nodes %s, %d in progress, %d failed, %d pending",
			st.Upgraded, st.Nodes, wordsOf(u).past, st.InProgress, len(st.Failed), len(st.Pending))}
	const most = 10
	for _, w := range waits[:min(len(waits), most)] {
		c.Message += "; " + w
	}
	if n := len(waits) - most; n > 0 {
		c.Message += fmt.Sprintf("; and %d more", n)
	}
	switch {
	case !complete:
		c.Status, c.Reason = metav1.ConditionFalse, edgev1.ReasonInProgress
	case u.Spec.Stop:
		c.Reason = edgev1.ReasonStopped
	case len(st.Failed) > 0:
		c.Reason = edgev1.ReasonNodesFailed
	case len(st.Pending) > 0, st.InProgress > 0: // a pending one that is now tried again
		c.Reason = edgev1.ReasonNodesPending
	default:
		c.Reason = edgev1.ReasonSucceeded
	}
	return c
}

// walkGroup advances the group's nodes in progress and starts new ones up to its
// concurrency. It returns the group's status and how many nodes are in progress.
func (x *run) walkGroup(ctx context.Context, g *group, stoppedBy string) (edgev1.GroupStatus, int32) {
	gs := edgev1.GroupStatus{Selector: g.selector, Nodes: int32(len(g.nodes)), StoppedBy: stoppedBy}
	var inProgress, blocked int32 // blocked could not be started
	fail := func(n *corev1.Node, reason string) {
		reason = truncate(reason)
		x.failed[n.Name] = reason
		if gs.StoppedBy == "" {
			gs.StoppedBy = n.Name
		}
		x.event(n, corev1.EventTypeWarning, "NodeFailed", n.Name+": "+reason)
	}
	var startable, left []*corev1.Node // left are those that a killed upgrade left under maintenance
	for _, n := range g.nodes {
		rec := readRecord(n)
		ours, held := x.holds(n), x.others.Has(rec.UID)
		switch failure, failed := x.failed[n.Name]; {
		case x.renewed != nil && n.Name == x.renewed.Name:
			switch reason := x.renewalOverdue(); {
			case failed: // the renewal goes on nevertheless
			case reason != "":
				fail(n, reason)
			default:
				inProgress++
			}
		case ours && failed: // the failure was recorded, but not yet the node's end
			x.finish(n, rec, failure)
		case ours:
			done, reason := true, x.overdue(n)
			if reason != "" {
				x.finish(n, rec, reason)
			} else {
				done, reason = x.advance(ctx, n, rec)
			}
			switch {
			case !done:
				inProgress++
				x.waitsFor(n.Name, reason)
			case reason == "":
				gs.Upgraded++
			default:
				fail(n, reason)
			}
		case failed:
		case !held && x.mayStart(n) && undecided(n, x.now): // left by a killed upgrade
			inProgress++
			x.waitsFor(n.Name, "the switch of another EdgeNodeUpgrade may still be at work on the host")
			if x.complete {
				x.pending.Insert(n.Name)
			}
		case x.reached(n) && !held && !x.complete && x.overdue(n) != "":
			fail(n, x.overdue(n))
		case x.reached(n) && (!held || x.switches()):
			// Not mayStart: a newer upgrade may have labelled it.
			if !held && x.mayStart(n) && x.adopt(n) { // look again: the write may fail
				x.waiting = true
				if x.complete {
					x.pending.Insert(n.Name)
				}
			}
			gs.Upgraded++
		case x.complete && !x.wasPending.Has(n.Name): // not this upgrade's any more
		default:
			if x.complete { // pending until its record is seen or it fails
				x.pending.Insert(n.Name)
			}
			switch {
			case !x.mayStart(n):
			case x.taint.under(n):
				left = append(left, n)
			default:
				startable = append(startable, n)
			}
		}
	}

	for _, n := range append(left, startable...) {
		switch {
		case gs.StoppedBy != "":
			x.failed[n.Name] = fmt.Sprintf("not %s: %s failed in its group", wordsOf(x.u).past, gs.StoppedBy)
		case !x.available(n):
			x.pending.Insert(n.Name)
		case x.u.Spec.Stop:
			x.failed[n.Name] = fmt.Sprintf("not %s: the upgrade was stopped", wordsOf(x.u).past)
		case int(inProgress+blocked) >= g.concurrency:
			x.waiting = true
		case x.others.Has(readRecord(n).UID): // it has its own limits
			x.waitsFor(n.Name, fmt.Sprintf("the EdgeNodeUpgrade %s is still at work on it", readRecord(n).Upgrade))
			x.waiting = true
		case x.overdue(n) != "":
			fail(n, x.overdue(n))
		default:
			reason, err := "", cmp.Or(x.settingsErr, x.rangeErr)
			if err == nil && x.needsStep(n) {
				err = x.stepErr
			}
			if err == nil {
				reason, err = x.start(ctx, g, n)
			}
			switch {
			case err != nil:
				x.block(n, err)
				blocked++
				x.waiting = true
			case reason != "":
				fail(n, reason)
			default:
				inProgress++
			}
		}
	}
	return gs, inProgress
}

// start cordons a node and begins its drain, or, when it is not Ready, sets its target at once. A
// host step without a drain begins at once too.
// It returns a failure reason when the node cannot be upgraded.
func (x *run) start(ctx context.Context, g *group, n *corev1.Node) (string, error) {
	if reason := x.unfit(n); reason != "" {
		return reason, nil
	}
	if _, reason, err := x.needsRenewal(ctx, n); err != nil || reason != "" {
		return reason, err
	}
	ready, undrained := nodes.IsReady(n), x.stepsUndrained(n)
	if ready && !undrained && !killedCordon(n) {
		// With a killed run's cordon, the drain fails the node instead, and undoes the cordon.
		pods, err := x.podsOn(ctx, n.Name)
		if err != nil {
			return "", err
		}
		if reason := x.undrainable(pods); reason != "" {
			return reason, nil
		}
	}
	m := x.change(n)
	if readRecord(n).UID != "" && !x.u.Spec.NeedsMaintenance() { // of a killed upgrade
		x.taint.end(m)
	}
	rec := nodeRecord{Upgrade: x.u.Name, UID: x.u.UID, Phase: phaseDraining, Since: metav1.NewTime(x.now), Group: &g.index}
	nodes.SetLabel(m, edgev1.LabelSwitch, "")
	if x.switches() {
		nodes.SetLabel(m, edgev1.LabelSwitch, string(x.u.UID))
	}
	if !n.Spec.Unschedulable && !undrained || killedCordon(n) {
		m.Spec.Unschedulable = true
		m.Annotations[edgev1.AnnotationUpgradeCordon] = CordonValue(x.u)
		rec.Cordoned = true
	}
	switch {
	case undrained: // Ready, else it is not available
		x.setPhase(m, rec, phaseStepping)
	case ready:
		m.Annotations[edgev1.AnnotationUpgrade] = nodes.Encode(rec)
	default:
		x.setTarget(m, rec)
	}
	x.event(n, corev1.EventTypeNormal, "NodeStarted", n.Name)
	return "", nil
}

// killedCordon reports whether a node starting its upgrade is cordoned by an earlier upgrade.
func killedCordon(n *corev1.Node) bool {
	return n.Spec.Unschedulable && n.Annotations[edgev1.AnnotationUpgradeCordon] != ""
}

// adopt counts in a node that already runs the target: it gets the build label, and what
// a killed upgrade left on it is undone. It returns false when there is nothing to do.
func (x *run) adopt(n *corev1.Node) bool {
	_, record := n.Annotations[edgev1.AnnotationUpgrade]
	// Of a node converted before, or reverted, only leftovers are to be undone.
	runs := x.runsTarget(n)
	relabel := runs && n.Labels[edgev1.LabelBuild] != x.u.Spec.Build
	// A killed upgrade's target would still be installed.
	_, stale := n.Annotations[edgev1.AnnotationTargetVersion]
	if t, ok := nodes.Decode[edgev1.Target](n, edgev1.AnnotationTargetVersion); !runs || ok && t.Versions == x.u.Spec.Versions {
		stale = false
	}
	if !record && !killedCordon(n) && !relabel && !stale && !convert.Switching(n) {
		return false
	}
	m := x.change(n)
	x.clean(m)
	convert.Settle(m)
	if relabel {
		x.labelBuild(m)
	}
	if stale {
		m.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(x.target())
	}
	return true
}

// clean takes a killed upgrade's record off a node, and its cordon.
func (x *run) clean(m *corev1.Node) {
	if readRecord(m).UID != "" {
		x.taint.end(m)
	}
	delete(m.Annotations, edgev1.AnnotationUpgrade)
	delete(m.Labels, edgev1.LabelSwitch)
	if killedCordon(m) {
		m.Spec.Unschedulable = false
		delete(m.Annotations, edgev1.AnnotationUpgradeCordon)
	}
}

// advance moves a node in progress on. It returns done and, on failure, the reason; if not done,
// what it waits for.
func (x *run) advance(ctx context.Context, n *corev1.Node, rec nodeRecord) (bool, string) {
	var done bool
	var reason string
	switch rec.Phase {
	case phaseDraining:
		done, reason = x.drain(ctx, n, rec)
	case phaseClearing:
		done, reason = x.clear(ctx, n, rec)
	case phaseStepping:
		done, reason = x.awaitStep(ctx, n, rec)
	case phaseSwitching:
		done, reason = x.awaitSwitch(ctx, n, rec)
	case phaseReturning, phaseSettling:
		done, reason = x.bringBack(ctx, n, rec)
	default:
		done, reason = x.awaitTarget(n, rec)
	}
	if done && reason == "" && rec.Phase == phaseUpgrading && x.needsStep(n) { // it was not Ready before
		x.beginStep(n, rec)
		return false, ""
	}
	worked := rec.Phase == phaseSwitching || rec.Phase == phaseUpgrading
	if done && reason == "" && worked && x.u.Spec.NeedsMaintenance() && x.taint.under(n) {
		x.startReturn(n, rec)
		return false, ""
	}
	if done {
		x.finish(n, rec, reason)
	}
	return done, reason
}

// undrainable returns why a node cannot be emptied, "" if it can.
func (x *run) undrainable(pods []*corev1.Pod) string {
	reason := unowned(pods)
	if reason == "" && x.u.Spec.NeedsMaintenance() {
		reason = x.taint.staticLeft(pods)
	}
	return reason
}

func (x *run) drain(ctx context.Context, n *corev1.Node, rec nodeRecord) (bool, string) {
	if x.u.Spec.Stop {
		return true, fmt.Sprintf("not %s: the upgrade was stopped while the node was draining", wordsOf(x.u).past)
	}
	pods, err := x.podsOn(ctx, n.Name)
	if err != nil {
		return x.tryAgain(n, err)
	}
	if reason := x.undrainable(pods); reason != "" {
		return true, reason
	}
	left := evictable(pods)
	if len(left) == 0 {
		if x.u.Spec.NeedsMaintenance() {
			x.setPhase(x.change(n), rec, phaseClearing)
		} else {
			x.work(x.change(n), rec)
		}
		return false, ""
	}
	refused := ""
	if err := x.evict(ctx, left); err != nil { // the drain timeout is the limit for it too
		refused = ": " + err.Error()
	}
	if timeout := x.u.Spec.DrainTimeoutOrDefault(); x.now.Sub(rec.Since.Time) > timeout {
		return true, podsLeft("drain", left, timeout) + refused
	}
	return false, "drain: waits for " + podNames(left) + refused
}

// tryAgain keeps a node in progress after an error that says nothing about the node, until it is overdue.
func (x *run) tryAgain(n *corev1.Node, err error) (bool, string) {
	x.block(n, err)
	return false, ""
}

func (x *run) awaitTarget(n *corev1.Node, rec nodeRecord) (bool, string) {
	if x.runsTarget(n) && nodes.IsReady(n) {
		return true, ""
	}
	agent := ""
	if c := nodes.Condition(n, edgev1.ConditionEdgeSoftwareCurrent); c != nil && c.Status == corev1.ConditionFalse {
		agent = fmt.Sprintf(": %s: %s", c.Reason, c.Message)
	}
	if t, ok := nodes.Decode[edgev1.Target](n, edgev1.AnnotationFailedTarget); ok && t == x.target() {
		return true, "the node agent failed" + agent
	}
	v := x.u.Spec.Versions
	if timeout := x.u.Spec.NodeTimeoutOrDefault(); x.now.Sub(rec.Since.Time) > timeout {
		return true, fmt.Sprintf("not Ready on kubelet %s and 2k8s-kube-api %s within %s%s", v.Kubelet, v.KubeAPI, timeout, agent)
	}
	return false, fmt.Sprintf("not Ready yet on kubelet %s and 2k8s-kube-api %s%s", v.Kubelet, v.KubeAPI, agent)
}

// finish labels a node upgraded with no failure, or else reverts its target, then undoes
// the upgrade's cordon unless someone else changed it, and drops the upgrade's record.
func (x *run) finish(n *corev1.Node, rec nodeRecord, failure string) {
	m := x.change(n)
	// If only 2k8s-hub was kept from saying so.
	arrived := strings.HasPrefix(failure, notPossible) && (rec.Phase == phaseUpgrading || rec.Phase == phaseSwitching) && x.arrived(n)
	if failure == "" || arrived || x.staysEdge(n, rec, failure) {
		convert.Settle(m)
	}
	if failure == "" || arrived && !x.needsStep(n) {
		x.labelBuild(m)
	}
	if failure == "" {
		x.event(n, corev1.EventTypeNormal, wordsOf(x.u).event, n.Name)
	} else if rec.Phase == phaseUpgrading && !arrived {
		delete(m.Annotations, edgev1.AnnotationTargetVersion)
		if v := rec.Previous; v != nil { // not what it reports now: that may be half of the target
			m.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(edgev1.Target{Build: n.Labels[edgev1.LabelBuild], Versions: *v})
		}
	}
	// While draining, only a killed upgrade's: the taint alone may be someone else's.
	_, listed := m.Annotations[x.taint.annotation()]
	if x.u.Spec.NeedsMaintenance() && (listed || rec.Phase != phaseDraining) {
		x.taint.end(m)
	}
	if rec.Cordoned {
		if m.Annotations[edgev1.AnnotationUpgradeCordon] == CordonValue(x.u) {
			m.Spec.Unschedulable = false
			delete(m.Annotations, edgev1.AnnotationUpgradeCordon)
		} else {
			x.event(n, corev1.EventTypeWarning, "CordonChanged", fmt.Sprintf(
				"%s left as it is: its %s is not %s", n.Name, edgev1.AnnotationUpgradeCordon, CordonValue(x.u)))
		}
	}
	delete(m.Annotations, edgev1.AnnotationUpgrade)
	delete(m.Labels, edgev1.LabelSwitch)
}

// labelBuild notes the build that a node now runs; a revert has none.
func (x *run) labelBuild(m *corev1.Node) {
	if b := x.u.Spec.Build; b != "" {
		m.Labels[edgev1.LabelBuild] = b
	}
}

// setPhase records a new phase on a node.
func (x *run) setPhase(m *corev1.Node, rec nodeRecord, phase string) {
	rec.Phase, rec.Since, rec.Job = phase, metav1.NewTime(x.now), false
	m.Annotations[edgev1.AnnotationUpgrade] = nodes.Encode(rec)
}

// work starts what the upgrade does to a node that is empty.
func (x *run) work(m *corev1.Node, rec nodeRecord) {
	switch x.u.Spec.ModeOrDefault() {
	case edgev1.ModeConvert:
		x.startSwitch(m, rec)
		x.settings.Prepare(m)
	case edgev1.ModeRevert:
		x.startSwitch(m, rec)
		convert.PrepareRevert(m)
	default:
		// On a node that is not Ready no pod would start: it gets its versions first.
		if x.needsStep(m) && (nodes.IsReady(m) || x.runsTarget(m)) {
			x.setPhase(m, rec, phaseStepping)
		} else {
			x.setTarget(m, rec)
		}
	}
}

// target names the upgrade too, so that a failure of the same versions in an earlier
// upgrade is not taken for one in this.
func (x *run) target() edgev1.Target {
	return edgev1.Target{Upgrade: string(x.u.UID), Build: x.u.Spec.Build, Versions: x.u.Spec.Versions}
}

// setTarget starts the upgrading phase: from here the node agent works.
func (x *run) setTarget(m *corev1.Node, rec nodeRecord) {
	if v, ok := nodes.Reported(m); ok {
		rec.Previous = &v
	}
	x.setPhase(m, rec, phaseUpgrading)
	m.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(x.target())
}

func (x *run) runsTarget(n *corev1.Node) bool {
	v, ok := nodes.Reported(n)
	return ok && v == x.u.Spec.Versions
}

// holds reports whether the upgrade is working on the node.
func (x *run) holds(n *corev1.Node) bool { return worksOn(x.u, n) }

// mayStart reports whether the upgrade may start a node.
func (x *run) mayStart(n *corev1.Node) bool { return !x.complete || x.retry.Has(n.Name) }

// compareWith fills others and, for a completed upgrade, retry.
func (x *run) compareWith(all []edgev1.EdgeNodeUpgrade, list []corev1.Node) {
	x.others, x.retry = sets.New[types.UID](), sets.New[string]()
	if x.complete && !x.u.Spec.Stop {
		x.retry = x.wasPending.Clone()
	}
	for i := range all {
		o := &all[i]
		if o.UID == x.u.UID {
			continue
		}
		x.others.Insert(o.UID)
		if x.retry.Len() > 0 && nodes.Older(x.u, o) && !isTrue(o, edgev1.UpgradeInvalid) && !apart(x.u, o) {
			x.retry.Delete(nodeSet(o, list).UnsortedList()...)
			if o.Spec.ModeOrDefault() == edgev1.ModeUpgrade && len(o.Spec.Nodes) == 0 { // removed nodes too
				clear(x.retry)
			}
		}
	}
}

// started reports whether an upgrade has passed its checks: its first pass writes Complete.
func started(u *edgev1.EdgeNodeUpgrade) bool {
	return meta.FindStatusCondition(u.Status.Conditions, edgev1.UpgradeComplete) != nil
}

// conflict returns an active upgrade that shares a node with u and goes first: one that has
// started, or is older. Age alone does not do: the name decides within a second.
func conflict(u *edgev1.EdgeNodeUpgrade, list []corev1.Node, all []edgev1.EdgeNodeUpgrade) *edgev1.EdgeNodeUpgrade {
	mine := nodeSet(u, list)
	for i := range all {
		o := &all[i]
		if o.UID == u.UID || !started(o) && !nodes.Older(o, u) || o.DeletionTimestamp != nil ||
			isTrue(o, edgev1.UpgradeInvalid) || isTrue(o, edgev1.UpgradeComplete) || apart(u, o) {
			continue
		}
		if mine.Intersection(nodeSet(o, list)).Len() > 0 {
			return o
		}
	}
	return nil
}

// nodeSet returns the names of the nodes an upgrade covers, also those it works on whose labels
// no group selects any more: none if it will be refused.
func nodeSet(u *edgev1.EdgeNodeUpgrade, list []corev1.Node) sets.Set[string] {
	groups, invalid := parseGroups(&u.Spec)
	if invalid != nil {
		return nil
	}
	set := sets.New(u.Spec.Nodes...)
	if set.Len() > 0 {
		return set
	}
	for i := range list {
		if n := &list[i]; concerns(u, n) && (covers(u, groups, n) || worksOn(u, n)) {
			set.Insert(n.Name)
		}
	}
	return set
}

// covers reports whether an upgrade without named nodes is for a node: a conversion or a
// revert takes only those that its groups select.
func covers(u *edgev1.EdgeNodeUpgrade, groups []*group, n *corev1.Node) bool {
	return u.Spec.ModeOrDefault() == edgev1.ModeUpgrade || groupOf(groups, n) < len(groups)-1
}

// selectNodes returns the nodes the upgrade covers and the total with the named nodes it
// cannot upgrade, which it adds to x.failed.
func (x *run) selectNodes(list []corev1.Node) ([]*corev1.Node, int) {
	rest := nodeSet(x.u, list)
	total := rest.Len()
	var out []*corev1.Node
	fail := func(name, reason string) {
		if x.failed[name] == "" && (!x.complete || x.wasPending.Has(name)) {
			x.failed[name] = reason
		}
	}
	for i := range list {
		n := &list[i]
		if !rest.Has(n.Name) {
			continue
		}
		rest.Delete(n.Name)
		if concerns(x.u, n) {
			out = append(out, n)
		} else {
			fail(n.Name, wordsOf(x.u).notConcerned)
		}
	}
	for name := range rest {
		fail(name, "node not found")
	}
	return out, total
}

// change returns a copy of a node to change; writeNodes writes it. Call it once per node.
func (x *run) change(n *corev1.Node) *corev1.Node {
	m := changeable(n)
	x.changes = append(x.changes, change{n, m})
	return m
}

func changeable(n *corev1.Node) *corev1.Node {
	m := n.DeepCopy()
	if m.Labels == nil {
		m.Labels = map[string]string{}
	}
	if m.Annotations == nil {
		m.Annotations = map[string]string{}
	}
	return m
}

// notWritten starts the reason of a node whose Node could not be written.
const notWritten = "its Node cannot be changed"

func (x *run) writeNodes(ctx context.Context) {
	for _, c := range x.changes {
		name := c.from.Name
		switch err := nodes.Patch(ctx, x.r.Client, c.to, c.from); {
		case err == nil || apierrors.IsNotFound(err):
			delete(x.blocked, name)
		case apierrors.IsConflict(err): // the next pass has the Node as it is now
			_, before := x.blockedBefore(c.from)
			x.conflicted = x.conflicted || !before
			fallthrough
		default:
			x.block(c.from, fmt.Errorf(notWritten+": %w", err))
		}
	}
}

// writeStatus patches the status: long lists that did not change are not sent.
func (x *run) writeStatus(ctx context.Context, st edgev1.EdgeNodeUpgradeStatus) error {
	if equality.Semantic.DeepEqual(x.u.Status, st) {
		return nil
	}
	orig := x.u.DeepCopy()
	x.u.Status = st
	return x.r.Client.Status().Patch(ctx, x.u, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
}

// observe keeps the result of an upgrade that has ended, also after a late stop, and says
// that it holds for the current generation.
func (x *run) observe(ctx context.Context) error {
	st := *x.u.Status.DeepCopy()
	st.ObservedGeneration, st.Blocked = x.u.Generation, nil
	for i := range st.Conditions {
		st.Conditions[i].ObservedGeneration = x.u.Generation
	}
	return x.writeStatus(ctx, st)
}

func (x *run) refuse(ctx context.Context, reason, msg string) error {
	st := *x.u.Status.DeepCopy()
	st.ObservedGeneration = x.u.Generation
	meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: edgev1.UpgradeInvalid,
		Status: metav1.ConditionTrue, Reason: reason, Message: msg, ObservedGeneration: x.u.Generation})
	x.event(nil, corev1.EventTypeWarning, reason, msg)
	return x.writeStatus(ctx, st)
}

// event records an event about the upgrade. One about a node must have it as related: the
// recorder merges events that differ only in their note.
func (x *run) event(related runtime.Object, eventType, reason, note string) {
	if n, ok := related.(*corev1.Node); ok && eventType == corev1.EventTypeNormal {
		if b, ok := x.blockedBefore(n); ok && strings.HasPrefix(b.Reason, notWritten) { // said at the first try
			return
		}
	}
	x.r.Recorder.Eventf(x.u, related, eventType, reason, eventAction, "%s", truncate(note))
}

// truncate keeps a failure's reason or an event's note within 1024 bytes, the limit of both.
func truncate(s string) string {
	const limit = 1024
	if len(s) <= limit {
		return s
	}
	return strings.ToValidUTF8(s[:limit-3], "") + "..."
}
