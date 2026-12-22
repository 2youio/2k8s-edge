package upgrade

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

const site = "topology.2you.io/site"

func inProgress(e *env, names ...string) []string {
	var out []string
	for _, n := range names {
		if e.phase(n) != "" {
			out = append(out, n)
		}
	}
	return out
}

func TestTwoGroupsInParallelOneAtATime(t *testing.T) {
	u := newUpgrade("u", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Groups = groups(site+"=a", site+"=b") })
	e := newEnv(t, u, edgeNode("a1", site, "a"), edgeNode("a2", site, "a"), edgeNode("b1", site, "b"), edgeNode("b2", site, "b"))
	all := []string{"a1", "a2", "b1", "b2"}

	if res := e.reconcile("u"); res.RequeueAfter != 5*time.Second {
		t.Fatalf("requeue %v", res)
	}
	if got := inProgress(e, all...); strings.Join(got, ",") != "a1,b1" {
		t.Fatalf("in progress %v, want a1,b1", got)
	}
	if !e.cordoned("a1") || e.node("a1").Annotations[edgev1.AnnotationUpgradeCordon] != "EdgeNodeUpgrade/u" {
		t.Fatal("a1 not cordoned by the upgrade")
	}
	e.reconcile("u") // drained: no pods
	for _, n := range []string{"a1", "b1"} {
		if e.phase(n) != phaseUpgrading {
			t.Fatalf("%s phase %q", n, e.phase(n))
		}
	}
	e.agent("a1")
	e.reconcile("u")
	if got := inProgress(e, all...); strings.Join(got, ",") != "a2,b1" {
		t.Fatalf("in progress %v, want a2,b1: a2 starts only after a1", got)
	}
	a1 := e.node("a1")
	if a1.Spec.Unschedulable || a1.Labels[edgev1.LabelBuild] != "2027.01" || a1.Annotations[edgev1.AnnotationUpgradeCordon] != "" {
		t.Fatalf("a1 after upgrade: unschedulable %v, labels %v", a1.Spec.Unschedulable, a1.Labels)
	}
	e.agent("b1")
	e.reconcile("u")
	e.reconcile("u")
	e.agent("a2")
	e.agent("b2")
	e.reconcile("u")
	st := e.upgrade("u").Status
	c := e.complete("u")
	if c.Status != metav1.ConditionTrue || c.Reason != edgev1.ReasonSucceeded || st.Upgraded != 4 || st.Nodes != 4 {
		t.Fatalf("status %+v", st)
	}
	if len(st.Groups) != 3 || st.Groups[0].Upgraded != 2 || st.Groups[1].Upgraded != 2 || st.Groups[2].Nodes != 0 {
		t.Fatalf("groups %+v", st.Groups)
	}
	if res := e.reconcile("u"); res.RequeueAfter != 0 {
		t.Fatalf("complete upgrade requeued: %v", res)
	}
}

func TestConcurrency(t *testing.T) {
	u := newUpgrade("u", func(s *edgev1.EdgeNodeUpgradeSpec) {
		s.Groups = []edgev1.UpgradeGroup{{Selector: site + "=a", Concurrency: ptr.To[int32](3)}}
	})
	e := newEnv(t, u, edgeNode("n1", site, "a"), edgeNode("n2", site, "a"), edgeNode("n3", site, "a"), edgeNode("n4", site, "a"))
	e.reconcile("u")
	if got := inProgress(e, "n1", "n2", "n3", "n4"); len(got) != 3 {
		t.Fatalf("in progress %v, want 3", got)
	}
	if got := e.upgrade("u").Status.InProgress; got != 3 {
		t.Fatalf("status inProgress %d", got)
	}
}

func TestFailureStopsItsGroupOnly(t *testing.T) {
	u := newUpgrade("u", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Groups = groups(site+"=a", site+"=b") })
	e := newEnv(t, u, edgeNode("a1", site, "a"), edgeNode("a2", site, "a"), edgeNode("a3", site, "a"),
		edgeNode("b1", site, "b"), edgeNode("b2", site, "b"))
	e.reconcile("u")
	e.reconcile("u")
	e.agent("b1")
	e.clk.Step(21 * time.Minute) // a1 never reports
	e.reconcile("u")

	st := e.upgrade("u").Status
	f := failures(e.upgrade("u"))
	if !strings.Contains(f["a1"], "not Ready on kubelet v1.34.2 and 2k8s-kube-api 0.9.0 within 20m") {
		t.Fatalf("a1 reason %q", f["a1"])
	}
	for _, n := range []string{"a2", "a3"} {
		if f[n] != "not upgraded: a1 failed in its group" {
			t.Fatalf("%s reason %q", n, f[n])
		}
		if e.cordoned(n) || e.phase(n) != "" {
			t.Fatalf("%s touched", n)
		}
	}
	a1 := e.node("a1")
	if a1.Spec.Unschedulable || a1.Annotations[edgev1.AnnotationUpgrade] != "" {
		t.Fatal("a1 left cordoned or recorded")
	}
	if a1.Annotations[edgev1.AnnotationTargetVersion] != nodes.Encode(edgev1.Target{Build: "2026.12", Versions: oldVersions}) {
		t.Fatalf("a1 target not reverted: %s", a1.Annotations[edgev1.AnnotationTargetVersion])
	}
	if st.Groups[0].StoppedBy != "a1" {
		t.Fatalf("group 0 %+v", st.Groups[0])
	}
	if e.phase("b2") != phaseDraining {
		t.Fatal("group b did not go on")
	}
	e.reconcile("u")
	e.agent("b2")
	e.reconcile("u")
	if c := e.complete("u"); c.Status != metav1.ConditionTrue || c.Reason != edgev1.ReasonNodesFailed {
		t.Fatalf("complete %+v", c)
	}
	if e.upgrade("u").Status.Upgraded != 2 || !strings.Contains(e.events(), "NodeFailed a1") {
		t.Fatal("b nodes not upgraded or no event")
	}
	// A later pass keeps the failures and touches nothing.
	e.reconcile("u")
	if len(failures(e.upgrade("u"))) != 3 || e.cordoned("a2") {
		t.Fatal("later pass changed a stopped group")
	}
}

func TestAgentRollbackFailsNode(t *testing.T) {
	e := newEnv(t, newUpgrade("u", nil), edgeNode("n1"), edgeNode("n2"))
	e.reconcile("u")
	e.reconcile("u")
	e.agentFails("n1", edgev1.ReasonRolledBack, "kubelet v1.34.2 not healthy within 5m0s")
	e.reconcile("u")
	f := failures(e.upgrade("u"))
	if f["n1"] != "the node agent failed: RolledBack: kubelet v1.34.2 not healthy within 5m0s" {
		t.Fatalf("n1 reason %q", f["n1"])
	}
	if f["n2"] != "not upgraded: n1 failed in its group" {
		t.Fatalf("no groups: n2 reason %q", f["n2"])
	}
	if e.cordoned("n1") {
		t.Fatal("n1 left cordoned")
	}
}

func TestOfflineNodePendingThenUpgraded(t *testing.T) {
	e := newEnv(t, newUpgrade("u", nil), edgeNode("n1"), edgeNode("n2"))
	e.tun["n1"] = true
	e.reconcile("u")
	if e.phase("n1") != "" || e.cordoned("n1") || e.phase("n2") != phaseDraining {
		t.Fatal("n1 should be skipped and n2 started")
	}
	e.reconcile("u")
	e.agent("n2")
	res := e.reconcile("u")
	u := e.upgrade("u")
	if c := e.complete("u"); c.Status != metav1.ConditionTrue || c.Reason != edgev1.ReasonNodesPending {
		t.Fatalf("complete %+v", c)
	}
	if strings.Join(u.Status.Pending, ",") != "n1" || u.Status.Upgraded != 1 || res.RequeueAfter != 30*time.Second {
		t.Fatalf("status %+v, requeue %v", u.Status, res)
	}
	delete(e.tun, "n1") // tunnel back
	e.reconcile("u")
	if c := e.complete("u"); c.Status != metav1.ConditionTrue || c.Reason != edgev1.ReasonNodesPending {
		t.Fatalf("complete %+v while n1 is in progress", c)
	}
	e.reconcile("u")
	e.agent("n1")
	e.reconcile("u")
	u = e.upgrade("u")
	if len(u.Status.Pending) != 0 || u.Status.Upgraded != 2 || e.complete("u").Reason != edgev1.ReasonSucceeded {
		t.Fatalf("status %+v", u.Status)
	}
}

func TestNotReadyNodeWithoutTunnelIsPendingNotUpgraded(t *testing.T) {
	n := edgeNode("n1")
	setReady(n, false)
	e := newEnv(t, newUpgrade("u", nil), n)
	e.tun["n1"] = true
	e.reconcile("u")
	u := e.upgrade("u")
	if e.cordoned("n1") || u.Status.Upgraded != 0 || strings.Join(u.Status.Pending, ",") != "n1" {
		t.Fatalf("status %+v", u.Status)
	}
}

func TestInvalidGroups(t *testing.T) {
	for _, tc := range []struct {
		sels         []string
		reason, want string
	}{
		{[]string{"inventory.2you.io/country_code in NL"}, edgev1.ReasonInvalidSelector, `group 1: selector "inventory.2you.io/country_code in NL" is not a valid label selector`},
		{[]string{"a=b", "  "}, edgev1.ReasonInvalidSelector, `group 2: selector "  "`},
		{[]string{"a=b", "c in (x,y)", "a==b"}, edgev1.ReasonDuplicate, `group 3: selector "a==b" repeats "a=b"`},
	} {
		u := newUpgrade("u", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Groups = groups(tc.sels...) })
		e := newEnv(t, u, edgeNode("n1", "a", "b"))
		e.reconcile("u")
		c := meta.FindStatusCondition(e.upgrade("u").Status.Conditions, edgev1.UpgradeInvalid)
		if c == nil || c.Status != metav1.ConditionTrue || c.Reason != tc.reason || !strings.Contains(c.Message, tc.want) {
			t.Fatalf("%v: condition %+v", tc.sels, c)
		}
		if e.cordoned("n1") || e.phase("n1") != "" {
			t.Fatal("node touched")
		}
		e.update(u, func() { u.Spec.Stop, u.Generation = true, 2 })
		e.reconcile("u")
		if e.cordoned("n1") {
			t.Fatal("node touched after Invalid")
		}
		st := e.upgrade("u").Status
		if st.ObservedGeneration != 2 || len(st.Conditions) != 1 || st.Conditions[0].ObservedGeneration != 2 || st.Conditions[0].Reason != tc.reason {
			t.Fatalf("a late stop is not observed: %+v", st)
		}
	}
}

func TestLastGroupAndFirstGroupWins(t *testing.T) {
	cc := "inventory.2you.io/country_code"
	u := newUpgrade("u", func(s *edgev1.EdgeNodeUpgradeSpec) {
		s.Groups = groups(cc+" in (NL,DE)", cc+"=AU", "gpu=yes")
	})
	e := newEnv(t, u, edgeNode("nl", cc, "NL", "gpu", "yes"), edgeNode("de", cc, "DE"),
		edgeNode("au", cc, "AU"), edgeNode("fr", cc, "FR"), edgeNode("us", cc, "US"))
	e.reconcile("u")
	st := e.upgrade("u").Status
	want := []int32{2, 1, 0, 2}
	for i, g := range st.Groups {
		if g.Nodes != want[i] {
			t.Fatalf("group %d (%q) has %d nodes, want %d", i, g.Selector, g.Nodes, want[i])
		}
	}
	// One node of each non-empty group at a time: de (first of NL/DE), au, fr (first of the last group).
	if got := inProgress(e, "nl", "de", "au", "fr", "us"); strings.Join(got, ",") != "de,au,fr" {
		t.Fatalf("in progress %v", got)
	}
}

func TestNamedNodesOnly(t *testing.T) {
	u := newUpgrade("u", func(s *edgev1.EdgeNodeUpgradeSpec) {
		s.Groups = groups(site+"=a", site+"=b", site+"=c")
		s.Nodes = []string{"a2", "c1", "gone", "core1"}
	})
	core := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "core1"}}
	e := newEnv(t, u, edgeNode("a1", site, "a"), edgeNode("a2", site, "a"), edgeNode("b1", site, "b"),
		edgeNode("c1", site, "c"), core)
	e.reconcile("u")
	if got := inProgress(e, "a1", "a2", "b1", "c1"); strings.Join(got, ",") != "a2,c1" {
		t.Fatalf("in progress %v", got)
	}
	f := failures(e.upgrade("u"))
	if f["gone"] != "node not found" || f["core1"] != "not a 2k8s-edge node" || e.upgrade("u").Status.Nodes != 4 {
		t.Fatalf("failures %v", f)
	}
}

func TestDrainEvictsButKeepsDaemonSets(t *testing.T) {
	e := newEnv(t, newUpgrade("u", nil), edgeNode("n1"),
		pod("web", "n1", "ReplicaSet"), pod("calico", "n1", "DaemonSet"), pod("other", "n2", "ReplicaSet"))
	e.reconcile("u")
	if len(e.evicted) != 0 {
		t.Fatal("evicted before the cordon was written")
	}
	e.reconcile("u")
	if strings.Join(e.evicted, ",") != "web" || e.phase("n1") != phaseDraining {
		t.Fatalf("evicted %v, phase %s", e.evicted, e.phase("n1"))
	}
	if _, ok := e.node("n1").Annotations[edgev1.AnnotationTargetVersion]; ok {
		t.Fatal("target set before the drain finished")
	}
	e.reconcile("u")
	if e.phase("n1") != phaseUpgrading {
		t.Fatalf("phase %s after drain", e.phase("n1"))
	}
	var p corev1.Pod
	if err := e.c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "calico"}, &p); err != nil {
		t.Fatal("DaemonSet pod evicted")
	}
}

func TestDrainTimeout(t *testing.T) {
	e := newEnv(t, newUpgrade("u", func(s *edgev1.EdgeNodeUpgradeSpec) {
		s.DrainTimeout = &metav1.Duration{Duration: time.Minute}
	}), edgeNode("n1"), pod("db-0", "n1", "StatefulSet"), pod("db-1", "n1", "StatefulSet"))
	e.blocked["db-0"] = true
	e.blocked["db-1"] = true
	e.steps("u", 12)
	if e.phase("n1") != phaseDraining {
		t.Fatal("drain ended early")
	}
	e.steps("u", 2)
	f := failures(e.upgrade("u"))
	if f["n1"] != "drain: pods left after 1m0s: default/db-0, default/db-1" {
		t.Fatalf("reason %q", f["n1"])
	}
	n := e.node("n1")
	if n.Spec.Unschedulable || n.Annotations[edgev1.AnnotationTargetVersion] != "" {
		t.Fatal("node left cordoned or target set")
	}
}

func TestPodWithoutController(t *testing.T) {
	e := newEnv(t, newUpgrade("u", nil), edgeNode("n1"), edgeNode("n2"), pod("debug", "n1", ""),
		pod("static", "n2", "Node"))
	e.reconcile("u")
	f := failures(e.upgrade("u"))
	if f["n1"] != "drain: pod default/debug has no controller" {
		t.Fatalf("reason %q", f["n1"])
	}
	if e.cordoned("n1") || e.phase("n1") != "" {
		t.Fatal("n1 cordoned")
	}
	if f["n2"] != "not upgraded: n1 failed in its group" {
		t.Fatalf("n2 %q", f["n2"])
	}
}

func TestPodWithoutControllerUndoesKilledRunsCordon(t *testing.T) {
	n := edgeNode("n1")
	n.Spec.Unschedulable = true
	n.Annotations[edgev1.AnnotationUpgradeCordon] = "2026-12-04T00:00:00Z/pod/1"
	e := newEnv(t, newUpgrade("u", nil), n, pod("debug", "n1", ""))
	e.reconcile("u")
	e.reconcile("u")
	got := e.node("n1")
	if got.Spec.Unschedulable || got.Annotations[edgev1.AnnotationUpgradeCordon] != "" {
		t.Fatal("killed run's cordon not undone")
	}
	if f := failures(e.upgrade("u")); f["n1"] != "drain: pod default/debug has no controller" {
		t.Fatalf("failures %v", f)
	}
}

func TestPodWithoutControllerMidDrain(t *testing.T) {
	e := newEnv(t, newUpgrade("u", nil), edgeNode("n1"))
	e.reconcile("u")
	if err := e.c.Create(t.Context(), pod("debug", "n1", "")); err != nil {
		t.Fatal(err)
	}
	e.reconcile("u")
	if f := failures(e.upgrade("u")); f["n1"] != "drain: pod default/debug has no controller" || e.cordoned("n1") {
		t.Fatalf("failures %v", f)
	}
}

func TestMirrorAndFinishedPodsIgnored(t *testing.T) {
	mirror := pod("kube-proxy", "n1", "Node")
	mirror.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "x"}
	done := pod("job", "n1", "")
	done.Status.Phase = corev1.PodSucceeded
	e := newEnv(t, newUpgrade("u", nil), edgeNode("n1"), mirror, done)
	e.reconcile("u")
	e.reconcile("u")
	if e.phase("n1") != phaseUpgrading || len(e.evicted) != 0 {
		t.Fatalf("phase %s, evicted %v", e.phase("n1"), e.evicted)
	}
}

func TestOperatorCordonKept(t *testing.T) {
	n := edgeNode("n1")
	n.Spec.Unschedulable = true
	e := newEnv(t, newUpgrade("u", nil), n)
	e.reconcile("u")
	e.reconcile("u")
	e.agent("n1")
	e.reconcile("u")
	got := e.node("n1")
	if !got.Spec.Unschedulable || got.Annotations[edgev1.AnnotationUpgradeCordon] != "" || got.Labels[edgev1.LabelBuild] != "2027.01" {
		t.Fatalf("operator's cordon not kept or node not upgraded: %+v", got.ObjectMeta)
	}
}

func TestKilledRunsCordonTakenOver(t *testing.T) {
	n := edgeNode("n1")
	n.Spec.Unschedulable = true
	n.Annotations[edgev1.AnnotationUpgradeCordon] = "EdgeNodeUpgrade/killed"
	e := newEnv(t, newUpgrade("u", nil), n)
	e.reconcile("u")
	if e.node("n1").Annotations[edgev1.AnnotationUpgradeCordon] != "EdgeNodeUpgrade/u" {
		t.Fatal("cordon not taken over")
	}
	e.reconcile("u")
	e.agent("n1")
	e.reconcile("u")
	if e.cordoned("n1") {
		t.Fatal("taken-over cordon not undone")
	}
}

func TestCordonChangedDuringUpgrade(t *testing.T) {
	for _, value := range []string{"EdgeNodeUpgrade/other", ""} {
		e := newEnv(t, newUpgrade("u", nil), edgeNode("n1"))
		e.reconcile("u")
		e.reconcile("u")
		n := e.node("n1")
		e.update(n, func() { nodes.SetAnnotation(n, edgev1.AnnotationUpgradeCordon, value) })
		e.agent("n1")
		e.reconcile("u")
		got := e.node("n1")
		if !got.Spec.Unschedulable || got.Annotations[edgev1.AnnotationUpgradeCordon] != value {
			t.Fatalf("%q: node not left as it is", value)
		}
		if !strings.Contains(e.events(), "CordonChanged n1 left as it is") {
			t.Fatalf("%q: no warning", value)
		}
		if e.upgrade("u").Status.Upgraded != 1 {
			t.Fatal("node not counted upgraded")
		}
	}
}

func TestNotReadyNodeWithTunnelUpgradedWithoutDrain(t *testing.T) {
	n := edgeNode("n1")
	setReady(n, false)
	e := newEnv(t, newUpgrade("u", nil), n, pod("web", "n1", "ReplicaSet"), pod("debug", "n1", ""))
	e.reconcile("u")
	got := e.node("n1")
	if !got.Spec.Unschedulable || e.phase("n1") != phaseUpgrading || got.Annotations[edgev1.AnnotationTargetVersion] == "" {
		t.Fatalf("not cordoned and targeted: %+v", got.ObjectMeta)
	}
	e.reconcile("u")
	if len(e.evicted) != 0 {
		t.Fatal("not-Ready node drained")
	}
	// Reported but not yet Ready: wait.
	n = e.node("n1")
	e.update(n, func() { n.Annotations[edgev1.AnnotationVersion] = nodes.Encode(newVersions) })
	e.reconcile("u")
	if e.phase("n1") != phaseUpgrading {
		t.Fatal("finished before Ready")
	}
	e.setReady("n1", true)
	e.reconcile("u")
	if e.cordoned("n1") || e.upgrade("u").Status.Upgraded != 1 {
		t.Fatal("not uncordoned once Ready on the target")
	}
}

func TestStop(t *testing.T) {
	u := newUpgrade("u", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Groups = groups(site+"=a", site+"=b") })
	e := newEnv(t, u, edgeNode("a1", site, "a"), edgeNode("a2", site, "a"),
		edgeNode("b1", site, "b"), edgeNode("b2", site, "b"), pod("web", "b1", "ReplicaSet"))
	e.blocked["web"] = true
	e.reconcile("u")
	e.reconcile("u") // a1 upgrading, b1 draining
	if e.phase("a1") != phaseUpgrading || e.phase("b1") != phaseDraining {
		t.Fatal("setup")
	}
	e.update(u, func() { u.Spec.Stop = true })
	e.reconcile("u")
	if e.cordoned("b1") || e.phase("b1") != "" {
		t.Fatal("draining node not uncordoned on stop")
	}
	if e.complete("u").Status == metav1.ConditionTrue {
		t.Fatal("complete while a1 is in progress")
	}
	e.agent("a1")
	e.reconcile("u")
	st := e.upgrade("u").Status
	f := failures(e.upgrade("u"))
	if e.cordoned("a2") || e.cordoned("b2") || f["a2"] != "not upgraded: the upgrade was stopped" || f["b2"] == "" {
		t.Fatalf("failures %v", f)
	}
	if !strings.Contains(f["b1"], "stopped while the node was draining") || st.Upgraded != 1 || e.cordoned("a1") {
		t.Fatalf("status %+v", st)
	}
	if c := e.complete("u"); c.Status != metav1.ConditionTrue || c.Reason != edgev1.ReasonStopped {
		t.Fatalf("complete %+v", c)
	}
}

func TestSecondActiveUpgradeRefused(t *testing.T) {
	first := newUpgrade("first", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Nodes = []string{"n1", "n2"} })
	second := newUpgrade("second", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Nodes = []string{"n2"} })
	second.CreationTimestamp = metav1.NewTime(epoch.Add(time.Minute))
	apart := newUpgrade("apart", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Nodes = []string{"n3"} })
	apart.CreationTimestamp = second.CreationTimestamp
	e := newEnv(t, first, second, apart, edgeNode("n1"), edgeNode("n2"), edgeNode("n3"))
	e.reconcile("second")
	c := meta.FindStatusCondition(e.upgrade("second").Status.Conditions, edgev1.UpgradeInvalid)
	if c == nil || c.Reason != edgev1.ReasonConflict || !strings.Contains(c.Message, "first") {
		t.Fatalf("second: %+v", c)
	}
	e.reconcile("apart")
	if e.phase("n3") == "" {
		t.Fatal("non-overlapping upgrade refused")
	}
	e.reconcile("first")
	if e.phase("n1") == "" {
		t.Fatal("first did not start")
	}
	// A later upgrade after the first completed is accepted.
	e.reconcile("first")
	e.agent("n1")
	e.reconcile("first")
	e.reconcile("first")
	e.agent("n2")
	e.reconcile("first")
	third := newUpgrade("third", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Nodes = []string{"n2"}; s.Build = "2027.02" })
	third.CreationTimestamp = metav1.NewTime(epoch.Add(time.Hour))
	if err := e.c.Create(t.Context(), third); err != nil {
		t.Fatal(err)
	}
	e.reconcile("third")
	if meta.IsStatusConditionTrue(e.upgrade("third").Status.Conditions, edgev1.UpgradeInvalid) {
		t.Fatal("third refused after first completed")
	}
}

func TestNodeHeldByAnotherUpgradeWaits(t *testing.T) {
	other := newUpgrade("other", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Nodes = []string{"n1"} })
	n := edgeNode("n1")
	n.Annotations[edgev1.AnnotationUpgrade] = nodes.Encode(nodeRecord{Upgrade: "other", UID: other.UID, Phase: phaseUpgrading})
	other.Status.Conditions = []metav1.Condition{{Type: edgev1.UpgradeComplete, Status: metav1.ConditionFalse, Reason: "InProgress"}}
	u := newUpgrade("u", nil)
	u.Status.Conditions = other.Status.Conditions // started before other: no conflict check
	e := newEnv(t, other, u, n)
	if res := e.reconcile("u"); res.RequeueAfter == 0 || e.complete("u").Status == metav1.ConditionTrue {
		t.Fatal("u should wait for n1")
	}
	if r := readRecord(e.node("n1")); r.Upgrade != "other" {
		t.Fatal("record taken")
	}
	// A record of an upgrade that no longer exists is taken over.
	if err := e.c.Delete(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	e.reconcile("u")
	if r := readRecord(e.node("n1")); r.Upgrade != "u" {
		t.Fatal("stale record not taken over")
	}
}

func TestAlreadyCurrentNodeLabelledWithoutCordon(t *testing.T) {
	n := edgeNode("n1")
	n.Annotations[edgev1.AnnotationVersion] = nodes.Encode(newVersions)
	e := newEnv(t, newUpgrade("u", nil), n)
	e.reconcile("u")
	got := e.node("n1")
	if got.Spec.Unschedulable || got.Labels[edgev1.LabelBuild] != "2027.01" || e.upgrade("u").Status.Upgraded != 1 {
		t.Fatal("current node not labelled")
	}
}

func TestVersionLabelOnlyAfterTarget(t *testing.T) {
	e := newEnv(t, newUpgrade("u", nil), edgeNode("n1"))
	e.reconcile("u")
	e.reconcile("u")
	if e.node("n1").Labels[edgev1.LabelBuild] != "2026.12" {
		t.Fatal("label changed before the node reported")
	}
	e.agent("n1")
	e.reconcile("u")
	if e.node("n1").Labels[edgev1.LabelBuild] != "2027.01" {
		t.Fatal("label not set on success")
	}
}

func TestEarlierFailureOfTheSameVersions(t *testing.T) {
	n := edgeNode("n1")
	n.Annotations[edgev1.AnnotationFailedTarget] = nodes.Encode(edgev1.Target{Upgrade: "uid-first", Build: "2027.01", Versions: newVersions})
	e := newEnv(t, newUpgrade("u", nil), n)
	e.steps("u", 3)
	if e.phase("n1") != phaseUpgrading {
		t.Fatal("an earlier upgrade's failure must not fail the retry")
	}
}

func TestSupersededUpgradeHoldsPending(t *testing.T) {
	e := newEnv(t, newUpgrade("u", nil), edgeNode("n1"))
	e.tun["n1"] = true
	e.reconcile("u")
	newer := newUpgrade("newer", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Build = "2027.02" })
	newer.CreationTimestamp = metav1.NewTime(epoch.Add(time.Hour))
	if err := e.c.Create(t.Context(), newer); err != nil {
		t.Fatal(err)
	}
	delete(e.tun, "n1")
	if res := e.reconcile("u"); res.RequeueAfter != 0 || e.phase("n1") != "" {
		t.Fatal("superseded upgrade started a pending node")
	}
	if strings.Join(e.upgrade("u").Status.Pending, ",") != "n1" {
		t.Fatal("pending dropped")
	}
}

func TestFailureRecordedBeforeNodeCleanup(t *testing.T) {
	// Status says failed but the node still carries the record: the next pass cleans it.
	u := newUpgrade("u", nil)
	u.Status.Conditions = []metav1.Condition{{Type: edgev1.UpgradeComplete, Status: metav1.ConditionFalse, Reason: "InProgress"}}
	u.Status.Failed = []edgev1.NodeFailure{{Node: "n1", Reason: "x"}}
	n := edgeNode("n1")
	n.Spec.Unschedulable = true
	n.Annotations[edgev1.AnnotationUpgradeCordon] = CordonValue(u)
	n.Annotations[edgev1.AnnotationUpgrade] = nodes.Encode(nodeRecord{Upgrade: "u", UID: u.UID, Phase: phaseDraining, Cordoned: true})
	e := newEnv(t, u, n)
	e.reconcile("u")
	if e.cordoned("n1") || e.phase("n1") != "" || failures(e.upgrade("u"))["n1"] != "x" {
		t.Fatal("not cleaned")
	}
}

func TestDeletedUpgradeIgnored(t *testing.T) {
	e := newEnv(t)
	if res := e.reconcile("gone"); res.RequeueAfter != 0 {
		t.Fatal("requeued")
	}
}

func TestHolderAndPredicate(t *testing.T) {
	n := edgeNode("n1")
	if holder(t.Context(), n) != nil {
		t.Fatal("no record, no request")
	}
	n.Annotations[edgev1.AnnotationUpgrade] = nodes.Encode(nodeRecord{Upgrade: "u"})
	if r := holder(t.Context(), n); len(r) != 1 || r[0].Name != "u" {
		t.Fatalf("requests %v", r)
	}
	o := n.DeepCopy()
	if agentReported(updateEvent(o, n)) {
		t.Fatal("no change passed")
	}
	n.Annotations[edgev1.AnnotationVersion] = "x"
	if !agentReported(updateEvent(o, n)) {
		t.Fatal("version change filtered")
	}
	n = o.DeepCopy()
	setReady(n, false)
	if !agentReported(updateEvent(o, n)) {
		t.Fatal("Ready change filtered")
	}
}

func TestCompletedUpgradeTouchesNoOtherNode(t *testing.T) {
	// After a hub restart every upgrade is reconciled again: an old one must not downgrade.
	e := newEnv(t, newUpgrade("u", nil), edgeNode("n1"))
	e.steps("u", 2)
	e.agent("n1")
	e.reconcile("u")
	n := e.node("n1")
	e.update(n, func() {
		n.Annotations[edgev1.AnnotationVersion] = nodes.Encode(edgev1.Versions{Kubelet: "v1.35.0", KubeAPI: "1.0.0"})
	})
	if err := e.c.Create(t.Context(), edgeNode("n2")); err != nil {
		t.Fatal(err)
	}
	before := e.upgrade("u").Status
	e.reconcile("u")
	if e.phase("n1") != "" || e.phase("n2") != "" || e.upgrade("u").Status.Upgraded != before.Upgraded {
		t.Fatal("completed upgrade touched a node")
	}
	// Also while it retries a pending node.
	e = newEnv(t, newUpgrade("u", nil), edgeNode("n1"))
	e.tun["n1"] = true
	e.reconcile("u")
	if err := e.c.Create(t.Context(), edgeNode("n0")); err != nil {
		t.Fatal(err)
	}
	delete(e.tun, "n1")
	e.reconcile("u")
	if e.phase("n0") != "" || e.phase("n1") == "" || e.complete("u").Status != metav1.ConditionTrue {
		t.Fatal("only the pending node may start, and Complete stays True")
	}
}

func TestStopAfterCompleteKeepsTheResult(t *testing.T) {
	u := newUpgrade("u", nil)
	e := newEnv(t, u, edgeNode("n1"))
	e.tun["n1"] = true
	e.reconcile("u")
	e.update(u, func() { u.Spec.Stop, u.Generation = true, 2 }) // the fake client does not count generations
	delete(e.tun, "n1")
	e.reconcile("u")
	if e.phase("n1") != "" || e.complete("u").Reason != edgev1.ReasonNodesPending {
		t.Fatal("a stop after completion must start nothing and keep the result")
	}
	if g := e.upgrade("u").Status.ObservedGeneration; g != 2 || e.complete("u").ObservedGeneration != 2 {
		t.Fatalf("observedGeneration %d, %+v", g, e.complete("u"))
	}
}

func TestStopKeepsOfflineNodePending(t *testing.T) {
	e := newEnv(t, newUpgrade("u", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Stop = true }), edgeNode("n1"), edgeNode("n2"))
	e.tun["n1"] = true
	e.reconcile("u")
	u := e.upgrade("u")
	if strings.Join(u.Status.Pending, ",") != "n1" || len(u.Status.Failed) != 1 || u.Status.Failed[0].Node != "n2" {
		t.Fatalf("status %+v", u.Status)
	}
}

func TestKilledUpgradeLeftoversOnCurrentNode(t *testing.T) {
	n := edgeNode("n1")
	n.Spec.Unschedulable = true
	n.Annotations[edgev1.AnnotationVersion] = nodes.Encode(newVersions)
	n.Annotations[edgev1.AnnotationUpgradeCordon] = "EdgeNodeUpgrade/killed"
	n.Annotations[edgev1.AnnotationUpgrade] = nodes.Encode(nodeRecord{Upgrade: "killed", UID: "gone"})
	n.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(edgev1.Target{Upgrade: "gone", Versions: oldVersions})
	e := newEnv(t, newUpgrade("u", nil), n)
	e.reconcile("u")
	got, _ := nodes.Decode[edgev1.Target](e.node("n1"), edgev1.AnnotationTargetVersion)
	if got.Versions != newVersions {
		t.Fatalf("killed upgrade's target left: %+v", got)
	}
	if e.cordoned("n1") || e.phase("n1") != "" || e.node("n1").Annotations[edgev1.AnnotationUpgrade] != "" {
		t.Fatal("killed upgrade's cordon and record left on a node that runs the target")
	}
}

func TestTransientListErrorDoesNotFailTheNode(t *testing.T) {
	e := newEnv(t, newUpgrade("u", nil), edgeNode("n1"))
	down := true
	e.r.Pods = interceptor.NewClient(e.c.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, o ...client.ListOption) error {
			if down {
				return errors.New("apiserver down")
			}
			return c.List(ctx, l, o...)
		}})
	reconcile := func() error {
		_, err := e.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "u"}})
		return err
	}
	if reconcile() == nil || len(failures(e.upgrade("u"))) != 0 || e.complete("u").Status == metav1.ConditionTrue {
		t.Fatal("start: want an error and no failed node")
	}
	down = false
	e.reconcile("u")
	down = true
	if reconcile() == nil || len(failures(e.upgrade("u"))) != 0 || e.phase("n1") != phaseDraining {
		t.Fatal("drain: want an error and no failed node")
	}
}

func TestLongReasonFitsTheSchema(t *testing.T) {
	e := newEnv(t, newUpgrade("u", nil), edgeNode("n1"))
	e.steps("u", 2)
	e.agentFails("n1", edgev1.ReasonInstallFailed, strings.Repeat("é", 3000))
	e.reconcile("u")
	if got := len(failures(e.upgrade("u"))["n1"]); got > 1024 || got < 1020 {
		t.Fatalf("reason has %d bytes", got)
	}
}

func TestPendingKeptWhenItsStartErrors(t *testing.T) {
	e := newEnv(t, newUpgrade("u", nil), edgeNode("n1"))
	e.tun["n1"] = true
	e.reconcile("u")
	delete(e.tun, "n1")
	e.r.Pods = interceptor.NewClient(e.c.(client.WithWatch), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("apiserver down")
		}})
	if _, err := e.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "u"}}); err == nil {
		t.Fatal("no error")
	}
	if got := e.upgrade("u").Status.Pending; strings.Join(got, ",") != "n1" {
		t.Fatalf("pending %v", got)
	}
	e.r.Pods = e.c
	e.reconcile("u")
	if e.phase("n1") != phaseDraining {
		t.Fatal("n1 not tried again")
	}
}

func TestNodeCountIsStable(t *testing.T) {
	u := newUpgrade("u", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Nodes = []string{"n1", "gone"} })
	e := newEnv(t, u, edgeNode("n1"))
	for range 3 {
		e.reconcile("u")
		if st := e.upgrade("u").Status; st.Nodes != 2 || len(st.Failed) != 1 {
			t.Fatalf("status %+v", st)
		}
	}
}

func TestNewerUpgradeOfOtherNodesDoesNotSupersede(t *testing.T) {
	newer := newUpgrade("newer", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Nodes = []string{"n2"} })
	newer.CreationTimestamp = metav1.NewTime(epoch.Add(time.Hour))
	u := newUpgrade("u", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Nodes = []string{"n1"} })
	e := newEnv(t, u, newer, edgeNode("n1"), edgeNode("n2"))
	e.tun["n1"] = true
	e.reconcile("u")
	delete(e.tun, "n1")
	e.reconcile("u")
	if e.phase("n1") != phaseDraining {
		t.Fatal("n1 not tried again")
	}
}

func TestPendingKeptWhenItsNodeWriteFails(t *testing.T) {
	e := newEnv(t, newUpgrade("u", nil), edgeNode("n1"))
	e.tun["n1"] = true
	e.reconcile("u")
	delete(e.tun, "n1")
	e.r.Client = interceptor.NewClient(e.c.(client.WithWatch), interceptor.Funcs{
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return errors.New("conflict")
		}})
	if _, err := e.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "u"}}); err == nil {
		t.Fatal("no error")
	}
	e.r.Client = e.c
	e.reconcile("u")
	if e.phase("n1") != phaseDraining {
		t.Fatal("n1 not tried again")
	}
	e.reconcile("u")
	if got := e.upgrade("u").Status.Pending; len(got) != 0 {
		t.Fatalf("pending %v while n1 is in progress", got)
	}
}

func TestCompletedUpgradeKeepsANewerLabel(t *testing.T) {
	n2 := edgeNode("n2")
	n2.Annotations[edgev1.AnnotationVersion] = nodes.Encode(newVersions)
	e := newEnv(t, newUpgrade("u", nil), edgeNode("n1"), n2)
	e.tun["n1"] = true
	e.steps("u", 2)
	n := e.node("n2")
	e.update(n, func() { n.Labels[edgev1.LabelBuild] = "2027.02" }) // a newer build of the same versions
	e.reconcile("u")
	if got := e.node("n2").Labels[edgev1.LabelBuild]; got != "2027.02" || e.upgrade("u").Status.Upgraded != 1 {
		t.Fatalf("label %s", got)
	}
}

func TestHalfDoneNodeIsRevertedWhole(t *testing.T) {
	e := newEnv(t, newUpgrade("u", nil), edgeNode("n1"))
	e.steps("u", 2)
	n := e.node("n1")
	e.update(n, func() {
		n.Annotations[edgev1.AnnotationVersion] = nodes.Encode(edgev1.Versions{Kubelet: newVersions.Kubelet, KubeAPI: oldVersions.KubeAPI})
	})
	e.clk.Step(21 * time.Minute)
	e.reconcile("u")
	if got := e.node("n1").Annotations[edgev1.AnnotationTargetVersion]; got != nodes.Encode(edgev1.Target{Build: "2026.12", Versions: oldVersions}) {
		t.Fatalf("target %s", got)
	}
}

func TestNoConflictWithAnInvalidUpgrade(t *testing.T) {
	bad := newUpgrade("bad", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Groups = groups("a in b") })
	u := newUpgrade("u", nil)
	u.CreationTimestamp = metav1.NewTime(epoch.Add(time.Minute))
	e := newEnv(t, bad, u, edgeNode("n1"))
	e.reconcile("u")
	if e.phase("n1") != phaseDraining {
		t.Fatal("refused for an upgrade that never runs")
	}
}

func TestLabelOfACurrentNodeIsTriedAgain(t *testing.T) {
	for _, wasPending := range []bool{false, true} {
		e := newEnv(t, newUpgrade("u", nil), edgeNode("n1"))
		if wasPending { // the upgrade completes, then the node runs the target after all
			e.tun["n1"] = true
			e.reconcile("u")
		}
		n := e.node("n1")
		e.update(n, func() { n.Annotations[edgev1.AnnotationVersion] = nodes.Encode(newVersions) })
		e.r.Client = interceptor.NewClient(e.c.(client.WithWatch), interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				return errors.New("conflict")
			}})
		if _, err := e.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "u"}}); err == nil {
			t.Fatal("no error")
		}
		e.r.Client = e.c
		e.steps("u", 2)
		if got := e.node("n1").Labels[edgev1.LabelBuild]; got != "2027.01" || e.complete("u").Reason != edgev1.ReasonSucceeded {
			t.Errorf("pending %v: label %s, %+v", wasPending, got, e.complete("u"))
		}
	}
}

func TestStartedUpgradeWinsWithinASecond(t *testing.T) {
	e := newEnv(t, newUpgrade("b", nil), edgeNode("n1"))
	e.reconcile("b")
	if err := e.c.Create(t.Context(), newUpgrade("a", nil)); err != nil { // the same creation time
		t.Fatal(err)
	}
	e.reconcile("a")
	e.reconcile("b")
	if !isTrue(e.upgrade("a"), edgev1.UpgradeInvalid) || isTrue(e.upgrade("b"), edgev1.UpgradeInvalid) {
		t.Fatal("want a refused and b going on")
	}
}

// eventLog keeps the related object and note of each event.
type eventLog map[string]string

func (l eventLog) Eventf(_, related runtime.Object, _, reason, _, note string, args ...any) {
	name := ""
	if n, ok := related.(*corev1.Node); ok {
		name = n.Name
	}
	l[reason+" "+name] = fmt.Sprintf(note, args...)
}

func TestEventsNameTheirNode(t *testing.T) {
	u := newUpgrade("u", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Groups = groups(site+"=a", site+"=b") })
	e := newEnv(t, u, edgeNode("a1", site, "a"), edgeNode("b1", site, "b"))
	log := eventLog{}
	e.r.Recorder = log
	e.steps("u", 2)
	e.agentFails("a1", edgev1.ReasonInstallFailed, strings.Repeat("é", 3000))
	e.agent("b1")
	e.reconcile("u")
	for _, k := range []string{"NodeStarted a1", "NodeStarted b1", "NodeFailed a1", "NodeUpgraded b1"} {
		if note, ok := log[k]; !ok || len(note) > 1024 {
			t.Errorf("%s: note of %d bytes, recorded %v", k, len(note), ok)
		}
	}
}

func TestDeletedPendingNodeFails(t *testing.T) {
	e := newEnv(t, newUpgrade("u", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Nodes = []string{"n1"} }), edgeNode("n1"))
	e.tun["n1"] = true
	e.reconcile("u")
	if err := e.c.Delete(t.Context(), e.node("n1")); err != nil {
		t.Fatal(err)
	}
	e.reconcile("u")
	if f := failures(e.upgrade("u")); f["n1"] != "node not found" || e.complete("u").Reason != edgev1.ReasonNodesFailed {
		t.Fatalf("failures %v, %+v", f, e.complete("u"))
	}
}
