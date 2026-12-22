package upgrade

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

func daemonPod(name, node string, ready bool, tolerations ...corev1.Toleration) *corev1.Pod {
	p := pod(name, node, "DaemonSet")
	p.OwnerReferences[0].Name = name
	p.Spec.Tolerations = tolerations
	if ready {
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	}
	return p
}

const defaultTaint = maintenance(edgev1.TaintMaintenance)

func underMaintenance(n *corev1.Node) bool { return defaultTaint.under(n) }

func (e *env) deletePods(names ...string) {
	e.t.Helper()
	for _, name := range names {
		if err := e.c.Delete(e.t.Context(), pod(name, "", "")); err != nil {
			e.t.Fatal(err)
		}
	}
}

func maintained(name string) *edgev1.EdgeNodeUpgrade {
	return newUpgrade(name, func(s *edgev1.EdgeNodeUpgradeSpec) { s.EvictApplications = true })
}

func TestMaintenance(t *testing.T) {
	u := maintained("u")
	e := newEnv(t, edgeNode("a"), u, daemonPod("app", "a", true), daemonPod("broken", "a", false),
		daemonPod("brief", "a", true, corev1.Toleration{Operator: corev1.TolerationOpExists, TolerationSeconds: ptr.To[int64](60)}),
		daemonPod("cni", "a", true, corev1.Toleration{Operator: corev1.TolerationOpExists}))
	e.steps("u", 3)
	if e.phase("a") != phaseClearing || underMaintenance(e.node("a")) {
		t.Fatalf("phase %q: a pod that may be starting was not given time", e.phase("a"))
	}
	e.steps("u", 6)
	n := e.node("a")
	if got := n.Annotations[defaultTaint.annotation()]; got != "default/app,default/brief,default/broken:not-ready" || !nodes.HasTaint(n, defaultTaint.taint()) {
		t.Fatalf("annotation %q, taints %v", got, n.Spec.Taints)
	}
	if !strings.Contains(e.events(), "not waited for later: default/broken") {
		t.Error("no word on the broken one")
	}
	if e.phase("a") != phaseClearing || len(e.evicted) != 0 {
		t.Fatalf("phase %q, evicted %v", e.phase("a"), e.evicted)
	}
	e.deletePods("app", "broken", "brief")
	e.steps("u", 1)
	if e.phase("a") != phaseUpgrading {
		t.Fatalf("phase %q", e.phase("a"))
	}
	e.agent("a")
	e.steps("u", 1)
	n = e.node("a")
	if e.phase("a") != phaseReturning || nodes.HasTaint(n, defaultTaint.taint()) || n.Labels[edgev1.LabelBuild] != "2027.01" || !n.Spec.Unschedulable {
		t.Fatalf("phase %q, %v %v", e.phase("a"), n.Labels, n.Spec)
	}
	if err := e.c.Create(t.Context(), daemonPod("app", "a", false)); err != nil {
		t.Fatal(err)
	}
	e.clk.Step(2 * time.Minute) // brief makes no pod: it is not for this node any more
	e.steps("u", 1)
	if e.phase("a") != phaseReturning {
		t.Fatalf("phase %q with a pod that is not Ready", e.phase("a"))
	}
	app := daemonPod("app", "a", true)
	if err := e.c.Status().Update(t.Context(), app); err != nil {
		t.Fatal(err)
	}
	e.steps("u", 3)
	if e.phase("a") != phaseSettling || !strings.Contains(e.events(), "without a pod on the node now: default/brief") {
		t.Fatalf("phase %q", e.phase("a"))
	}
	e.clk.Step(90 * time.Second)
	e.steps("u", 1)
	if n := e.node("a"); e.phase("a") != "" || n.Spec.Unschedulable || underMaintenance(n) || e.upgrade("u").Status.Upgraded != 1 {
		t.Errorf("phase %q, %v", e.phase("a"), n.Annotations)
	}
	if !strings.Contains(e.events(), "not Ready, as before: default/broken") {
		t.Error("no word on the broken one at the end")
	}
}

func TestMaintenanceFailures(t *testing.T) {
	ends := func(t *testing.T, e *env, want string) {
		t.Helper()
		n := e.node("a")
		if f := failures(e.upgrade("u"))["a"]; !strings.Contains(f, want) || underMaintenance(n) || n.Spec.Unschedulable {
			t.Errorf("failure %q, want %q; %v %v", f, want, n.Annotations, n.Spec)
		}
	}
	t.Run("a pod does not leave", func(t *testing.T) {
		e := newEnv(t, edgeNode("a"), maintained("u"), daemonPod("app", "a", true))
		e.steps("u", 4)
		e.clk.Step(11 * time.Minute)
		e.steps("u", 1)
		ends(t, e, "maintenance: pods left after 10m0s: default/app")
	})
	t.Run("stopped", func(t *testing.T) {
		u := maintained("u")
		e := newEnv(t, edgeNode("a"), u, daemonPod("app", "a", true))
		e.steps("u", 4)
		e.update(u, func() { u.Spec.Stop = true })
		e.steps("u", 1)
		ends(t, e, "not upgraded: the upgrade was stopped")
	})
	t.Run("a static pod", func(t *testing.T) {
		p := pod("static", "a", "Node")
		p.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "x"}
		e := newEnv(t, edgeNode("a"), maintained("u"), p)
		e.steps("u", 2)
		ends(t, e, "static pod default/static")
	})
	t.Run("a DaemonSet does not come back", func(t *testing.T) {
		e := newEnv(t, edgeNode("a"), maintained("u"), daemonPod("app", "a", true))
		e.steps("u", 3)
		e.deletePods("app")
		e.steps("u", 1)
		e.agent("a")
		e.steps("u", 1)
		if err := e.c.Create(t.Context(), daemonPod("app", "a", false)); err != nil {
			t.Fatal(err)
		}
		e.clk.Step(21 * time.Minute)
		e.steps("u", 2)
		ends(t, e, "upgraded, but not Ready again within 20m0s: DaemonSets default/app")
		if n := e.node("a"); n.Labels[edgev1.LabelBuild] != "2027.01" {
			t.Error("the node runs the build, but its label says another")
		}
	})
}

// TestNoTaintWhenNotReady: nobody would take the pods off, so an upgrade goes on without.
func TestNoTaintWhenNotReady(t *testing.T) {
	e := newEnv(t, edgeNode("a"), maintained("u"), daemonPod("app", "a", true))
	e.steps("u", 1)
	e.setReady("a", false)
	e.steps("u", 2)
	if n := e.node("a"); e.phase("a") != phaseUpgrading || underMaintenance(n) {
		t.Fatalf("phase %q, taints %v", e.phase("a"), n.Spec.Taints)
	}

	e = newSwitchEnv(t, kubeEdgeNode("a"), newSwitch("u", edgev1.ModeConvert, named("a")), daemonPod("app", "a", true))
	e.steps("u", 1)
	e.setReady("a", false)
	e.steps("u", 2)
	if n := e.node("a"); e.phase("a") != phaseClearing || underMaintenance(n) {
		t.Fatalf("phase %q, taints %v: only a Ready node can be switched", e.phase("a"), n.Spec.Taints)
	}
	e.clk.Step(11 * time.Minute)
	e.steps("u", 1)
	if f := failures(e.upgrade("u")); f["a"] != "maintenance: the node is not Ready" {
		t.Errorf("failures %v", f)
	}
}

// TestLeftUnderMaintenance: such a node goes first, and what was Ready before is still waited for.
func TestLeftUnderMaintenance(t *testing.T) {
	b := edgeNode("b")
	b.Annotations[defaultTaint.annotation()] = "default/app"
	e := newEnv(t, edgeNode("a"), b, maintained("u"), daemonPod("app", "b", false))
	e.steps("u", 1)
	if e.phase("a") != "" || e.phase("b") != phaseDraining {
		t.Fatalf("phases %q, %q", e.phase("a"), e.phase("b"))
	}
	e.steps("u", 2)
	if n := e.node("b"); n.Annotations[defaultTaint.annotation()] != "default/app" || !nodes.HasTaint(n, defaultTaint.taint()) {
		t.Errorf("%v %v", n.Annotations, n.Spec.Taints)
	}
}

// TestLeftoverEndsWithAFailedDrain: nothing else would take the taint of a killed upgrade off.
func TestLeftoverEndsWithAFailedDrain(t *testing.T) {
	a := edgeNode("a")
	a.Annotations[defaultTaint.annotation()] = "default/app"
	nodes.AddTaint(a, defaultTaint.taint())
	e := newEnv(t, a, maintained("u"), pod("web", "a", "ReplicaSet"))
	e.steps("u", 1)
	e.clk.Step(11 * time.Minute)
	e.steps("u", 1)
	if n := e.node("a"); !strings.Contains(failures(e.upgrade("u"))["a"], "drain: pods left") || underMaintenance(n) {
		t.Errorf("%v, %v %v", failures(e.upgrade("u")), n.Annotations, n.Spec.Taints)
	}
}

func TestMaintenanceTaint(t *testing.T) {
	const key = "example.com/maintenance"
	e := newEnv(t, edgeNode("a"), maintained("u"), daemonPod("app", "a", true),
		daemonPod("cni", "a", true, corev1.Toleration{Key: key, Operator: corev1.TolerationOpExists}))
	e.r.MaintenanceTaint = key
	e.steps("u", 3)
	n := e.node("a")
	if !nodes.HasTaint(n, &corev1.Taint{Key: key, Effect: corev1.TaintEffectNoExecute}) || n.Annotations[key+"-daemonsets"] != "default/app" || underMaintenance(n) {
		t.Errorf("%v %v", n.Annotations, n.Spec.Taints)
	}
	for key, ok := range map[string]bool{key: true, edgev1.TaintMaintenance: true, "": false, "a b": false, "example.com/maint-": false, "example.com/" + strings.Repeat("a", 60): false} {
		if err := CheckMaintenanceTaint(key); (err == nil) != ok {
			t.Errorf("%q: %v", key, err)
		}
	}
}

// TestKilledMaintenance: the next upgrade lets back what a deleted one left off.
func TestKilledMaintenance(t *testing.T) {
	u := maintained("u")
	e := newEnv(t, edgeNode("a"), u, daemonPod("app", "a", true))
	e.steps("u", 4)
	if err := e.c.Delete(t.Context(), &edgev1.EdgeNodeUpgrade{ObjectMeta: metav1.ObjectMeta{Name: "u"}}); err != nil {
		t.Fatal(err)
	}
	if !underMaintenance(e.node("a")) {
		t.Fatal("not under maintenance")
	}
	if err := e.c.Create(t.Context(), newUpgrade("next", nil)); err != nil {
		t.Fatal(err)
	}
	e.steps("next", 1)
	if underMaintenance(e.node("a")) {
		t.Error("the taint is left")
	}
}

// TestGroupKept: a node stays in the group it started in, though its new label is another's.
func TestGroupKept(t *testing.T) {
	version := func(name string) *corev1.Node { return edgeNode(name, edgev1.LabelBuild, "2026.10") }
	u := newUpgrade("u", func(s *edgev1.EdgeNodeUpgradeSpec) {
		s.EvictApplications = true
		s.Groups = []edgev1.UpgradeGroup{{Selector: edgev1.LabelBuild + "=2026.10"}}
	})
	e := newEnv(t, version("a"), version("b"), u, daemonPod("app", "a", true))
	e.steps("u", 3)
	e.deletePods("app")
	e.steps("u", 1)
	e.agent("a")
	e.steps("u", 3)
	if e.phase("a") != phaseReturning || e.phase("b") != "" {
		t.Fatalf("phases %q, %q", e.phase("a"), e.phase("b"))
	}
}

func TestStaticPodOnAKilledRunsNode(t *testing.T) {
	a := edgeNode("a")
	a.Spec.Unschedulable = true
	a.Annotations[edgev1.AnnotationUpgradeCordon] = "x"
	p := pod("static", "a", "Node")
	p.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "x"}
	e := newEnv(t, a, maintained("u"), p)
	e.steps("u", 3)
	if f := failures(e.upgrade("u")); !strings.Contains(f["a"], "static pod") || e.cordoned("a") {
		t.Errorf("failures %v", f)
	}
}
