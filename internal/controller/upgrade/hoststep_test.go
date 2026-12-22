package upgrade

import (
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/hoststep"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

func stepTemplate(revision string) *corev1.PodTemplate {
	return &corev1.PodTemplate{ObjectMeta: metav1.ObjectMeta{Namespace: hoststep.Namespace, Name: hoststep.Name, Labels: map[string]string{"edge.2you.io/host-step": revision}},
		Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, AutomountServiceAccountToken: ptr.To(false),
			NodeSelector: map[string]string{edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge}, Containers: []corev1.Container{{Name: "step", Image: "step:1"}}}}}
}

// newStep is an upgrade with the host step of revision r1, to the versions that nodes have already.
func newStep(name string, f func(*edgev1.EdgeNodeUpgradeSpec)) *edgev1.EdgeNodeUpgrade {
	return newUpgrade(name, func(s *edgev1.EdgeNodeUpgradeSpec) {
		s.Versions, s.HostStep = oldVersions, &edgev1.HostStep{Revision: "r1"}
		if f != nil {
			f(s)
		}
	})
}

func (e *env) stepped(name string) string { return e.node(name).Labels[edgev1.LabelHostStep] }

// jobOn returns the only Job of a node.
func (e *env) jobOn(node string) *batchv1.Job {
	e.t.Helper()
	var found *batchv1.Job
	for _, j := range e.jobs() {
		if j.Spec.Template.Spec.NodeName == node {
			if found != nil {
				e.t.Fatalf("two Jobs on %s", node)
			}
			found = &j
		}
	}
	if found == nil {
		e.t.Fatalf("no Job on %s: %s", node, e.complete("u").Message)
	}
	return found
}

func TestHostStepAlone(t *testing.T) {
	e := newEnv(t, newStep("u", nil), stepTemplate("r1"), edgeNode("a"), edgeNode("b"), pod("web", "a", "ReplicaSet"))
	e.steps("u", 5)
	if len(e.evicted) != 1 || !e.cordoned("a") || e.phase("a") != phaseStepping || e.cordoned("b") || len(e.jobs()) != 1 {
		t.Fatalf("evicted %v, a in %q, b cordoned %v, %d Jobs", e.evicted, e.phase("a"), e.cordoned("b"), len(e.jobs()))
	}
	job := e.jobOn("a")
	notes := job.Spec.Template.Annotations
	if job.Namespace != hoststep.Namespace || notes["edge.2you.io/build"] != "2027.01" || notes["edge.2you.io/kubelet-version"] != oldVersions.Kubelet {
		t.Errorf("Job in %s, annotations %v", job.Namespace, notes)
	}
	if e.stepped("a") != "" || !strings.Contains(e.complete("u").Message, "a: host step: ") {
		t.Errorf("before its end: %q, %s", e.stepped("a"), e.complete("u").Message)
	}
	e.jobEnds("a", "")
	e.steps("u", 6)
	if a := e.node("a"); e.stepped("a") != "r1" || a.Spec.Unschedulable || a.Labels[edgev1.LabelBuild] != "2027.01" || e.phase("a") != "" {
		t.Errorf("a: %v, %v", a.Labels, a.Annotations)
	}
	e.jobEnds("b", "")
	e.steps("u", 4)
	if st := e.upgrade("u").Status; e.complete("u").Reason != edgev1.ReasonSucceeded || st.Upgraded != 2 {
		t.Errorf("status %+v", st)
	}
}

// TestHostStepBeforeVersions: a failure of the versions does not undo the step, and the next upgrade does not repeat it.
func TestHostStepBeforeVersions(t *testing.T) {
	n := edgeNode("a")
	e := newEnv(t, newStep("u", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Versions = newVersions }), stepTemplate("r1"), n)
	e.steps("u", 4)
	if _, ok := e.node("a").Annotations[edgev1.AnnotationTargetVersion]; ok || e.phase("a") != phaseStepping {
		t.Fatalf("in %q, %v", e.phase("a"), e.node("a").Annotations)
	}
	e.jobEnds("a", "")
	e.steps("u", 2)
	if e.phase("a") != phaseUpgrading || e.stepped("a") != "r1" {
		t.Fatalf("in %q", e.phase("a"))
	}
	e.agentFails("a", edgev1.ReasonRolledBack, "x")
	e.steps("u", 2)
	if e.complete("u").Reason != edgev1.ReasonNodesFailed || e.stepped("a") != "r1" {
		t.Fatalf("%+v", e.complete("u"))
	}
	if err := e.c.Create(t.Context(), newStep("v", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Versions = newVersions })); err != nil {
		t.Fatal(err)
	}
	e.steps("v", 3)
	if e.phase("a") != phaseUpgrading || len(e.jobs()) != 1 {
		t.Errorf("in %q with %d Jobs", e.phase("a"), len(e.jobs()))
	}
}

func TestNothingForHostStep(t *testing.T) {
	n := edgeNode("a", edgev1.LabelHostStep, "r1")
	e := newEnv(t, newStep("u", nil), stepTemplate("r1"), n)
	e.steps("u", 3)
	if a := e.node("a"); e.complete("u").Reason != edgev1.ReasonSucceeded || a.Labels[edgev1.LabelBuild] != "2027.01" || a.Spec.Unschedulable || len(e.jobs()) != 0 {
		t.Errorf("%+v, %v, %d Jobs", e.complete("u"), a.Labels, len(e.jobs()))
	}
}

func TestHostStepWithoutDrain(t *testing.T) {
	undrained := func(v edgev1.Versions) func(*edgev1.EdgeNodeUpgradeSpec) {
		return func(s *edgev1.EdgeNodeUpgradeSpec) { s.Versions, s.HostStep.WithoutDrain = v, true }
	}
	bare := pod("bare", "a", "") // would fail a drain
	e := newEnv(t, newStep("u", undrained(oldVersions)), stepTemplate("r1"), edgeNode("a"), bare)
	e.steps("u", 2)
	if e.cordoned("a") || e.phase("a") != phaseStepping || len(e.jobs()) != 1 {
		t.Fatalf("cordoned %v, in %q, %d Jobs", e.cordoned("a"), e.phase("a"), len(e.jobs()))
	}
	e.jobEnds("a", "")
	e.steps("u", 3)
	if e.complete("u").Reason != edgev1.ReasonSucceeded || len(e.evicted) != 0 || strings.Contains(e.events(), "CordonChanged") {
		t.Errorf("%+v, evicted %v", e.complete("u"), e.evicted)
	}

	e = newEnv(t, newStep("u", undrained(newVersions)), stepTemplate("r1"), edgeNode("a"), pod("web", "a", "ReplicaSet"))
	e.steps("u", 3)
	if !e.cordoned("a") || len(e.evicted) != 1 {
		t.Errorf("new versions without a drain: evicted %v", e.evicted)
	}
}

// TestHostStepTakesOverACordon that a killed upgrade has left.
func TestHostStepTakesOverACordon(t *testing.T) {
	n := edgeNode("a")
	n.Spec.Unschedulable, n.Annotations[edgev1.AnnotationUpgradeCordon] = true, "EdgeNodeUpgrade/gone"
	e := newEnv(t, newStep("u", func(s *edgev1.EdgeNodeUpgradeSpec) { s.HostStep.WithoutDrain = true }), stepTemplate("r1"), n)
	e.steps("u", 2)
	e.jobEnds("a", "")
	e.steps("u", 3)
	if e.cordoned("a") || e.complete("u").Reason != edgev1.ReasonSucceeded {
		t.Errorf("cordoned %v, %+v", e.cordoned("a"), e.complete("u"))
	}
}

func TestHostStepFails(t *testing.T) {
	e := newEnv(t, newStep("u", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Versions = newVersions }), stepTemplate("r1"), edgeNode("a"), edgeNode("b"))
	e.steps("u", 4)
	e.jobEnds("a", "adding rules\nnft: unknown table\n")
	e.steps("u", 3)
	f := failures(e.upgrade("u"))
	a := e.node("a")
	if f["a"] != "host step: adding rules; nft: unknown table" || f["b"] != "not upgraded: a failed in its group" || e.upgrade("u").Status.Groups[0].StoppedBy != "a" {
		t.Errorf("failures %v", f)
	}
	if _, ok := a.Annotations[edgev1.AnnotationTargetVersion]; ok || a.Spec.Unschedulable || e.stepped("a") != "" || a.Labels[edgev1.LabelBuild] != "2026.12" {
		t.Errorf("a: %v, %v", a.Labels, a.Annotations)
	}
}

// TestHostStepLate: the reason has why the pod did not run, read before the Job ends.
func TestHostStepLate(t *testing.T) {
	e := newEnv(t, newStep("u", nil), stepTemplate("r1"), edgeNode("a"))
	e.steps("u", 4)
	job := e.jobOn("a")
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: job.Namespace, Labels: job.Spec.Template.Labels,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}}, Spec: job.Spec.Template.Spec,
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull", Message: "no such image"}}}}}}
	if err := e.c.Create(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	since := readRecord(e.node("a")).Since.Time
	e.clk.SetTime(since.Add(20*time.Minute - 4*time.Second))
	e.reconcile("u")
	if got := failures(e.upgrade("u"))["a"]; got != "host step: not done within 20m0s: ErrImagePull: no such image" {
		t.Errorf("reason %q", got)
	}
}

// TestHostStepNotReady: a node that a drain cannot reach gets its versions first, and then the step with a drain.
func TestHostStepNotReady(t *testing.T) {
	n := edgeNode("a")
	setReady(n, false)
	e := newEnv(t, newStep("u", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Versions = newVersions }), stepTemplate("r1"), n, pod("web", "a", "ReplicaSet"))
	e.steps("u", 2)
	if e.phase("a") != phaseUpgrading || len(e.evicted) != 0 {
		t.Fatalf("in %q", e.phase("a"))
	}
	e.agent("a")
	e.steps("u", 5)
	if e.phase("a") != phaseStepping || len(e.evicted) != 1 || !e.cordoned("a") {
		t.Fatalf("in %q, evicted %v", e.phase("a"), e.evicted)
	}
	e.jobEnds("a", "")
	e.steps("u", 3)
	if e.complete("u").Reason != edgev1.ReasonSucceeded || e.cordoned("a") {
		t.Errorf("%+v", e.complete("u"))
	}
}

// TestHostStepPending: offline, or not Ready with nothing but the step to get.
func TestHostStepPending(t *testing.T) {
	for name, away := range map[string]func(*env, bool){
		"offline":   func(e *env, away bool) { e.tun["a"] = away },
		"not Ready": func(e *env, away bool) { e.setReady("a", !away) },
	} {
		e := newEnv(t, newStep("u", nil), stepTemplate("r1"), edgeNode("a"))
		away(e, true)
		e.steps("u", 2)
		if st := e.upgrade("u").Status; len(st.Pending) != 1 || e.complete("u").Reason != edgev1.ReasonNodesPending || e.cordoned("a") {
			t.Fatalf("%s: %+v", name, st)
		}
		away(e, false)
		e.steps("u", 4)
		e.jobEnds("a", "")
		e.steps("u", 3)
		if st := e.upgrade("u").Status; len(st.Pending) != 0 || st.Upgraded != 1 || e.stepped("a") != "r1" || e.complete("u").Reason != edgev1.ReasonSucceeded {
			t.Errorf("%s, back: %+v", name, st)
		}
	}
}

func TestHostStepRefused(t *testing.T) {
	bad := stepTemplate("r1")
	bad.Template.Spec.RestartPolicy = corev1.RestartPolicyOnFailure
	for want, tmpl := range map[string]*corev1.PodTemplate{
		"does not exist":            nil,
		"is of revision r2, not r1": stepTemplate("r2"),
		"restartPolicy":             bad,
	} {
		e := newEnv(t, newStep("u", nil), edgeNode("a"))
		if tmpl != nil {
			if err := e.c.Create(t.Context(), tmpl); err != nil {
				t.Fatal(err)
			}
		}
		e.steps("u", 2)
		c := meta.FindStatusCondition(e.upgrade("u").Status.Conditions, edgev1.UpgradeInvalid)
		if c == nil || c.Reason != edgev1.ReasonNotConfigured || !strings.Contains(c.Message, want) || e.cordoned("a") {
			t.Errorf("%s: %+v", want, c)
		}
	}
}

// TestHostStepOfAnotherRevision: an old upgrade does not run the step of a new one, which takes its nodes over.
func TestHostStepOfAnotherRevision(t *testing.T) {
	tmpl := stepTemplate("r1")
	e := newEnv(t, newStep("u", nil), tmpl, edgeNode("a"), edgeNode("b"))
	e.steps("u", 4)
	e.update(tmpl, func() { tmpl.Labels["edge.2you.io/host-step"] = "r2" })
	e.jobEnds("a", "") // it has begun: it ends as usual
	e.steps("u", 5)
	st, c := e.upgrade("u").Status, e.complete("u")
	if e.stepped("a") != "r1" || c.Reason != edgev1.ReasonNodesPending || !strings.Contains(c.Message, "is of revision r2, not r1") || len(st.Pending) != 1 || e.cordoned("b") {
		t.Fatalf("%+v", st)
	}
	v := newStep("v", func(s *edgev1.EdgeNodeUpgradeSpec) { s.HostStep.Revision = "r2" })
	v.CreationTimestamp = metav1.NewTime(epoch.Add(time.Hour))
	if err := e.c.Create(t.Context(), v); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		e.steps("v", 6)
		e.steps("u", 1)
		e.jobEnds(name, "")
	}
	e.steps("v", 4)
	if e.stepped("a") != "r2" || e.stepped("b") != "r2" || e.complete("v").Reason != edgev1.ReasonSucceeded {
		t.Errorf("a %q, b %q, %+v", e.stepped("a"), e.stepped("b"), e.complete("v"))
	}
}

func TestHostStepStopped(t *testing.T) {
	u := newStep("u", nil)
	e := newEnv(t, u, stepTemplate("r1"), edgeNode("a"), edgeNode("b"))
	e.steps("u", 4)
	e.update(u, func() { u.Spec.Stop = true })
	e.steps("u", 2)
	if e.phase("a") != phaseStepping {
		t.Fatal("the step did not go on")
	}
	e.jobEnds("a", "")
	e.steps("u", 3)
	if e.stepped("a") != "r1" || e.stepped("b") != "" || e.complete("u").Reason != edgev1.ReasonStopped || len(e.jobs()) != 1 {
		t.Errorf("%+v", e.upgrade("u").Status)
	}
}

// TestHostStepUnderMaintenance: with evictApplications the step runs while the DaemonSets are off.
func TestHostStepUnderMaintenance(t *testing.T) {
	e := newEnv(t, newStep("u", func(s *edgev1.EdgeNodeUpgradeSpec) { s.EvictApplications, s.SettleTime = true, &metav1.Duration{} }),
		stepTemplate("r1"), edgeNode("a"), daemonPod("app", "a", true))
	e.steps("u", 4)
	if len(e.jobs()) != 0 || !nodes.HasTaint(e.node("a"), defaultTaint.taint()) {
		t.Fatalf("in %q with %d Jobs", e.phase("a"), len(e.jobs()))
	}
	e.deletePods("app")
	e.steps("u", 3)
	e.jobEnds("a", "")
	e.steps("u", 3)
	if nodes.HasTaint(e.node("a"), defaultTaint.taint()) || e.phase("a") != phaseReturning {
		t.Fatalf("in %q", e.phase("a"))
	}
	if err := e.c.Create(t.Context(), daemonPod("app", "a", true)); err != nil {
		t.Fatal(err)
	}
	e.steps("u", 4)
	if e.complete("u").Reason != edgev1.ReasonSucceeded || e.stepped("a") != "r1" || underMaintenance(e.node("a")) {
		t.Errorf("%+v", e.complete("u"))
	}
}

// TestStepThatCouldNotBeNoted: the Job ran, but the Node could not be written until the end.
func TestStepThatCouldNotBeNoted(t *testing.T) {
	e := newHubEnv(t, newStep("u", nil), stepTemplate("r1"), edgeNode("a"))
	pass := func(limit time.Duration, done func() bool) {
		t.Helper()
		if !e.until("u", 30*time.Second, limit, done) {
			t.Fatalf("phase %q, %+v", e.phase("a"), e.upgrade("u").Status)
		}
	}
	pass(5*time.Minute, func() bool { return e.phase("a") == phaseStepping })
	e.before = refuses("patch Node")
	pass(5*time.Minute, func() bool { return len(e.jobs()) == 1 })
	e.jobEnds("a", "")
	e.until("u", 30*time.Second, 18*time.Minute, func() bool { return false })
	if f := failures(e.upgrade("u")); len(f) > 0 {
		t.Fatal(f)
	}
	e.before = nil
	pass(10*time.Minute, func() bool {
		if e.phase("a") == phaseUpgrading {
			e.agent("a")
		}
		return e.complete("u").Status == metav1.ConditionTrue
	})
	if e.stepped("a") != "r1" || len(failures(e.upgrade("u"))) > 0 || len(e.jobs()) != 1 {
		t.Errorf("label %q, %+v", e.stepped("a"), e.upgrade("u").Status)
	}
}
