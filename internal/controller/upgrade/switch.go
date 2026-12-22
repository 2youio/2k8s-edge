package upgrade

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/convert"
	"github.com/2youio/2k8s-edge/internal/controller/hoststep"
	"github.com/2youio/2k8s-edge/internal/controller/nodegroup"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// words are how messages call what a mode does.
type words struct {
	past, event string
	// notConcerned is why a named node that is not one for the mode fails.
	notConcerned string
	// becomes is what a node is switched to.
	becomes string
}

var modeWords = map[edgev1.UpgradeMode]words{
	edgev1.ModeUpgrade: {past: "upgraded", event: "NodeUpgraded", notConcerned: "not a 2k8s-edge node"},
	edgev1.ModeConvert: {"converted", "NodeConverted", "not a KubeEdge node", "a 2k8s-edge node"},
	edgev1.ModeRevert:  {"reverted", "NodeReverted", "not converted from KubeEdge", "a KubeEdge node"},
}

// minNodeTimeout is what a switch needs with the way back, for which convert.sh keeps 5 minutes.
const minNodeTimeout = 10 * time.Minute

// switches reports whether the upgrade switches nodes between KubeEdge and 2k8s-edge.
func (x *run) switches() bool { return x.u.Spec.ModeOrDefault() != edgev1.ModeUpgrade }

func wordsOf(u *edgev1.EdgeNodeUpgrade) words { return modeWords[u.Spec.ModeOrDefault()] }

// concerns reports whether a node is one for the upgrade's mode, or has already been.
func concerns(u *edgev1.EdgeNodeUpgrade, n *corev1.Node) bool {
	switch u.Spec.Mode {
	case edgev1.ModeConvert:
		// A new kubelet reports before the node gets its label.
		return nodes.IsKubeEdge(n) || nodes.IsEdge(n) || nodes.IsConversion(n)
	case edgev1.ModeRevert:
		return nodes.IsKubeEdge(n) || nodes.IsConversion(n)
	}
	return nodes.IsEdge(n)
}

// apart reports whether two upgrades never start the same node: a conversion starts KubeEdge
// nodes, and an upgrade the others. While a node changes sides, its record keeps the other off.
func apart(a, b *edgev1.EdgeNodeUpgrade) bool {
	ma, mb := a.Spec.ModeOrDefault(), b.Spec.ModeOrDefault()
	return ma != mb && ma != edgev1.ModeRevert && mb != edgev1.ModeRevert
}

// readSettings reads what switches need. With an error it returns the reason to refuse an upgrade
// for, unless trying again may help.
func (x *run) readSettings(ctx context.Context) (string, error) {
	if x.r.Convert == nil {
		return edgev1.ReasonNoKubeEdge, fmt.Errorf("mode %s needs a cluster with KubeEdge, and the rights of deploy/kubeedge", x.u.Spec.Mode)
	}
	if t := x.u.Spec.NodeTimeoutOrDefault(); t < minNodeTimeout && !started(x.u) {
		return edgev1.ReasonNotConfigured, fmt.Errorf("nodeTimeout is %s, but a switch needs %s", t, minNodeTimeout)
	}
	var err error
	x.settings, err = convert.ReadSettings(ctx, x.r.Convert.Reader, x.u.Spec.Mode)
	if convert.IsInvalid(err) {
		return edgev1.ReasonNotConfigured, err
	}
	return "", err
}

// reached reports whether a node is what the upgrade makes of it.
func (x *run) reached(n *corev1.Node) bool {
	switch x.u.Spec.Mode {
	case edgev1.ModeConvert:
		return nodes.IsEdge(n) && !nodes.IsKubeEdge(n)
	case edgev1.ModeRevert:
		return nodes.IsKubeEdge(n) && !nodes.IsEdge(n)
	}
	return x.runsTarget(n) && !x.needsStep(n)
}

// arrived reports whether a node is Ready with what the work on it was to bring.
func (x *run) arrived(n *corev1.Node) bool {
	return nodes.IsReady(n) && (!x.switches() || x.reached(n)) && (x.u.Spec.Mode == edgev1.ModeRevert || x.runsTarget(n))
}

// available reports whether work on a node can start; until then it is pending. A switch needs
// a node that can run its Job, and a conversion one whose site and zone are settled: its pods
// find the endpoints of their site by them. A host step needs its PodTemplate, and a node that is Ready
// or gets so with the versions.
func (x *run) available(n *corev1.Node) bool {
	switch x.u.Spec.Mode {
	case edgev1.ModeConvert:
		return nodes.IsKubeEdge(n) && nodes.IsReady(n) && nodegroup.Settled(n)
	case edgev1.ModeRevert:
		return nodes.IsReady(n)
	}
	if x.needsStep(n) && (hoststep.IsInvalid(x.stepErr) || x.runsTarget(n) && !nodes.IsReady(n)) {
		return false
	}
	return x.r.Tunnels.HasTunnel(n.Name)
}

// unfit returns why a node can never be what the upgrade makes of it.
func (x *run) unfit(n *corev1.Node) string {
	if x.u.Spec.Mode == edgev1.ModeConvert && len(validation.IsDNS1123Label(n.Name)) > 0 {
		return "the name of a 2k8s-edge node must be one lower-case DNS label"
	}
	if x.u.Spec.Mode == edgev1.ModeConvert && (nodes.IsConversion(n) || nodes.IsEdge(n)) && !convert.Switching(n) {
		return "it is a 2k8s-edge node, but reports KubeEdge's kubelet without a revert"
	}
	if x.u.Spec.Mode == edgev1.ModeRevert && !nodes.IsConversion(n) {
		return wordsOf(x.u).notConcerned
	}
	return ""
}

// worksOn reports whether an upgrade is working on a node. For a switch a kubelet's word is not enough.
func worksOn(u *edgev1.EdgeNodeUpgrade, n *corev1.Node) bool {
	return readRecord(n).UID == u.UID && (u.Spec.ModeOrDefault() == edgev1.ModeUpgrade || switchOf(n) == string(u.UID))
}

// switchOf returns the UID of the upgrade that is switching a node.
func switchOf(n *corev1.Node) string {
	uid, _, _ := strings.Cut(n.Labels[edgev1.LabelSwitch], ".")
	return uid
}

// switchEnds returns by when a node's host has decided, or false if its switch has not begun.
func switchEnds(n *corev1.Node) (time.Time, bool) {
	_, until, _ := strings.Cut(n.Labels[edgev1.LabelSwitch], ".")
	s, err := strconv.ParseInt(until, 10, 64)
	return time.Unix(s, 0), err == nil
}

// undecided reports whether the host may still change sides, whatever has become of the upgrade.
func undecided(n *corev1.Node, now time.Time) bool {
	ends, ok := switchEnds(n)
	return ok && !now.After(ends)
}

func (x *run) startSwitch(m *corev1.Node, rec nodeRecord) {
	x.setPhase(m, rec, phaseSwitching)
	until := x.now.Add(x.u.Spec.NodeTimeoutOrDefault()).Unix()
	nodes.SetLabel(m, edgev1.LabelSwitch, fmt.Sprintf("%s.%d", x.u.UID, until))
}

// notReadyAs starts the failure of a switch whose end nobody has told.
const notReadyAs = "not Ready as "

// staysEdge reports whether a node that has failed is a 2k8s-edge node for good: its
// DaemonSets alone did not come back, or a revert has given up.
func (x *run) staysEdge(n *corev1.Node, rec nodeRecord, failure string) bool {
	switch rec.Phase {
	case phaseReturning, phaseSettling:
		return true
	case phaseSwitching:
		return x.u.Spec.Mode == edgev1.ModeRevert && nodes.IsEdge(n) && !nodes.IsKubeEdge(n) && !strings.HasPrefix(failure, convert.HostSwitched) &&
			(nodes.IsReady(n) || !strings.HasPrefix(failure, notReadyAs) && !strings.HasPrefix(failure, notPossible))
	}
	return false
}

// awaitSwitch makes the node's Job, and waits until the node is Ready as what it was switched to.
// Neither spec.stop nor an error ends it early: only the Job knows what the node runs.
func (x *run) awaitSwitch(ctx context.Context, n *corev1.Node, rec nodeRecord) (bool, string) {
	timeout := x.u.Spec.NodeTimeoutOrDefault()
	deadline, ok := switchEnds(n) // not from the record: the token lives as long
	if !ok {
		return true, "the record of its switch is not 2k8s-hub's"
	}
	late := x.now.After(deadline)
	if !rec.Job && !late {
		if x.settingsErr != nil {
			return false, ""
		}
		if err := x.r.Convert.Start(ctx, x.settings, x.u, n, x.now, deadline); err != nil {
			return x.tryAgain(n, fmt.Errorf("its Job: %w", err))
		}
		rec.Job = true
		x.change(n).Annotations[edgev1.AnnotationUpgrade] = nodes.Encode(rec)
		return false, ""
	}
	res, known := convert.Result{Active: true}, x.r.Convert != nil
	if known {
		got, err := x.r.Convert.Result(ctx, x.u, n)
		switch {
		case err == nil:
			res = got
		case !late:
			return x.tryAgain(n, fmt.Errorf("its Job: %w", err))
		default:
			known, res.Detail = false, err.Error()
		}
	}
	if res.Detail != "" && !nodes.IsReady(n) {
		res.Detail += "; the node is not Ready"
	}
	switched := x.arrived(n)
	switch {
	case switched && (!res.Active || late):
		return true, ""
	case !rec.Job && known && !res.Found: // else a pass before made it, and could not note that
		return true, "its Job could not be made within " + timeout.String() + x.because(n)
	case res.Failure != "":
		return true, truncate(res.Failure)
	case late:
		reason := fmt.Sprintf(notReadyAs+"%s within %s", wordsOf(x.u).becomes, timeout)
		if res.Detail != "" {
			reason += ": " + res.Detail
		}
		return true, reason
	case res.Detail != "":
		return false, res.Detail
	case res.Active:
		return false, "its Job is at work"
	}
	return false, "its Job has ended; the node is not Ready yet as " + wordsOf(x.u).becomes
}
