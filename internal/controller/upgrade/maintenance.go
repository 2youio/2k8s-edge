package upgrade

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"

	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

const (
	// readyGrace is how long a DaemonSet's pod may be not Ready before it counts as broken: it may
	// just be starting again. A broken one is not waited for later.
	readyGrace = 30 * time.Second
	// returnGrace is how long a DaemonSet may take to make its pod again. One that has made none
	// by then is gone, or no longer meant for this node.
	returnGrace = time.Minute
	// notReady marks a broken DaemonSet in the annotation.
	notReady = ":not-ready"
)

// maintenance is the key of the NoExecute taint that keeps the pods of DaemonSets off a node.
type maintenance string

// CheckMaintenanceTaint returns why a key will not do for the taint and its annotation.
func CheckMaintenanceTaint(key string) error {
	if errs := append(validation.IsQualifiedName(key), validation.IsQualifiedName(maintenance(key).annotation())...); len(errs) > 0 {
		return fmt.Errorf("%q: %s", key, strings.Join(errs, "; "))
	}
	return nil
}

func (k maintenance) taint() *corev1.Taint {
	return &corev1.Taint{Key: string(k), Effect: corev1.TaintEffectNoExecute}
}

// annotation lists the DaemonSets that left the node: "<namespace>/<name>[:not-ready],...".
func (k maintenance) annotation() string { return string(k) + "-daemonsets" }

func (k maintenance) listed(n *corev1.Node) []string {
	return strings.FieldsFunc(n.Annotations[k.annotation()], func(r rune) bool { return r == ',' })
}

// under reports whether DaemonSets are to come back on a node.
func (k maintenance) under(n *corev1.Node) bool {
	_, ok := n.Annotations[k.annotation()]
	return ok || nodes.HasTaint(n, k.taint())
}

// end lets the DaemonSets back without waiting for them.
func (k maintenance) end(m *corev1.Node) {
	nodes.RemoveTaint(m, k.taint())
	delete(m.Annotations, k.annotation())
}

// stays reports whether a pod tolerates the taint for good.
func (k maintenance) stays(p *corev1.Pod) bool {
	return slices.ContainsFunc(p.Spec.Tolerations, func(t corev1.Toleration) bool {
		return t.TolerationSeconds == nil && t.ToleratesTaint(klog.Background(), k.taint(), false)
	})
}

// staticLeft returns why the taint would never empty a node: a static pod stays whatever happens.
func (k maintenance) staticLeft(pods []*corev1.Pod) string {
	for _, p := range pods {
		if isMirror(p) && !k.stays(p) {
			return fmt.Sprintf("maintenance: static pod %s/%s does not tolerate the taint %s", p.Namespace, p.Name, k)
		}
	}
	return ""
}

// leaving returns the pods that the taint takes off.
func (k maintenance) leaving(pods []*corev1.Pod) []*corev1.Pod {
	return slices.DeleteFunc(slices.Clone(pods), func(p *corev1.Pod) bool { return skipDrain(p) || k.stays(p) })
}

// daemonSets returns which DaemonSets have pods among these, and whether one of them is Ready.
func daemonSets(pods []*corev1.Pod) map[string]bool {
	out := map[string]bool{}
	for _, p := range pods {
		if name := daemonSetOf(p); name != "" {
			out[name] = out[name] || p.DeletionTimestamp == nil && podReady(p)
		}
	}
	return out
}

func podReady(p *corev1.Pod) bool {
	return slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

// clear takes the pods of DaemonSets off a drained node, and then starts the work.
func (x *run) clear(ctx context.Context, n *corev1.Node, rec nodeRecord) (bool, string) {
	if x.u.Spec.Stop {
		return true, fmt.Sprintf("not %s: the upgrade was stopped while the DaemonSets' pods were leaving", wordsOf(x.u).past)
	}
	timeout := x.u.Spec.DrainTimeoutOrDefault()
	late := x.now.Sub(rec.Since.Time) > timeout
	tainted := nodes.HasTaint(n, x.taint.taint())
	if !tainted && !nodes.IsReady(n) { // nobody would take the pods off
		switch {
		case !x.switches() && !(x.needsStep(n) && x.runsTarget(n)):
			x.work(x.change(n), rec)
		case late:
			return true, "maintenance: the node is not Ready"
		}
		return false, "maintenance: waits for the node to be Ready"
	}
	pods, err := x.podsOn(ctx, n.Name)
	if err != nil {
		return x.tryAgain(n, err)
	}
	left := x.taint.leaving(pods)
	switch {
	case !tainted:
		return false, x.takeOff(n, rec, left)
	case len(left) == 0 && x.settingsErr == nil:
		return x.workOrRenew(ctx, n, rec, late)
	case late && len(left) == 0:
		return true, "maintenance: " + truncate(x.settingsErr.Error())
	case late:
		return true, podsLeft("maintenance", left, timeout)
	case len(left) > 0:
		return false, "maintenance: waits for " + podNames(left)
	}
	return false, ""
}

// takeOff puts the taint on, and notes which DaemonSets leave, or returns what it waits for.
func (x *run) takeOff(n *corev1.Node, rec nodeRecord, left []*corev1.Pod) string {
	before := x.taint.listed(n) // by a killed upgrade: they were Ready then
	var list, broken []string
	for name, ready := range daemonSets(left) {
		if !ready && !slices.Contains(before, name) {
			broken = append(broken, name)
			name += notReady
		}
		list = append(list, name)
	}
	if len(broken) > 0 {
		if x.now.Sub(rec.Since.Time) < readyGrace {
			slices.Sort(broken)
			return fmt.Sprintf("maintenance: gives DaemonSets %s to be Ready: %s", readyGrace, strings.Join(broken, ", "))
		}
		x.warnDaemonSets(n, "DaemonSetsNotReady", "not Ready now, so not waited for later", broken)
	}
	slices.Sort(list)
	m := x.change(n)
	nodes.AddTaint(m, x.taint.taint())
	m.Annotations[x.taint.annotation()] = strings.Join(list, ",")
	x.setPhase(m, rec, phaseClearing)
	return ""
}

func (x *run) warnDaemonSets(n *corev1.Node, reason, what string, names []string) {
	if len(names) > 0 {
		slices.Sort(names)
		x.event(n, corev1.EventTypeWarning, reason, fmt.Sprintf("%s: %s: %s", n.Name, what, strings.Join(names, ", ")))
	}
}

// startReturn lets the DaemonSets back on a node that is what it should be.
func (x *run) startReturn(n *corev1.Node, rec nodeRecord) {
	m := x.change(n)
	nodes.RemoveTaint(m, x.taint.taint())
	x.labelBuild(m)
	x.setPhase(m, rec, phaseReturning)
}

// bringBack waits until the DaemonSets that were Ready are so again, and then for the settle time.
func (x *run) bringBack(ctx context.Context, n *corev1.Node, rec nodeRecord) (bool, string) {
	since := x.now.Sub(rec.Since.Time)
	names := x.taint.listed(n)
	if len(names) == 0 {
		return true, ""
	}
	settling := rec.Phase == phaseSettling
	if settling && since < x.u.Spec.SettleTimeOrDefault() {
		return false, wordsOf(x.u).past + "; waits for the settle time to end"
	}
	pods, err := x.podsOn(ctx, n.Name)
	if err != nil {
		return x.tryAgain(n, err)
	}
	there := daemonSets(pods)
	var missing, gone, broken []string
	for _, entry := range names {
		name, wasBroken := strings.CutSuffix(entry, notReady)
		switch ready, made := there[name]; {
		case ready:
		case wasBroken:
			broken = append(broken, name)
		case made || since < returnGrace:
			missing = append(missing, name)
		default:
			gone = append(gone, name)
		}
	}
	if settling {
		x.warnDaemonSets(n, "DaemonSetsNotReady", "not Ready, as before", broken)
		return true, ""
	}
	if len(missing) == 0 {
		x.warnDaemonSets(n, "DaemonSetsGone", "without a pod on the node now", gone)
		x.setPhase(x.change(n), rec, phaseSettling)
		return false, ""
	}
	if timeout := x.u.Spec.NodeTimeoutOrDefault(); since > timeout {
		return true, fmt.Sprintf("%s, but not Ready again within %s: DaemonSets %s", wordsOf(x.u).past, timeout, strings.Join(missing, ", "))
	}
	return false, fmt.Sprintf("%s; waits for DaemonSets %s", wordsOf(x.u).past, strings.Join(missing, ", "))
}
