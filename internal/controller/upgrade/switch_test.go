package upgrade

import (
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/convert"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/controller/podcidr"
)

const kubeEdgeVersion = "v1.33.0-kubeedge-v1.20.0"

func kubeEdgeNode(name string, labels ...string) *corev1.Node {
	n := edgeNode(name, labels...)
	delete(n.Labels, edgev1.LabelEdgeAgent)
	n.Labels[edgev1.LabelEdgeRole] = ""
	n.Annotations = nil
	n.Status.NodeInfo.KubeletVersion = kubeEdgeVersion
	return n
}

func settings() *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: convert.SettingsName, Namespace: edgev1.Namespace},
		Data: map[string]string{"image": "convert:1", "hub-url": "wss://hub.example:443/tunnel", "node-labels": "example.com/a=b", "renew-pod-cidrs": "true"}}
}

// newSwitchEnv has a cluster with KubeEdge.
func newSwitchEnv(t *testing.T, objs ...client.Object) *env {
	e := newEnv(t, append(objs, settings())...)
	e.r.Convert = &convert.Jobs{Client: e.c, Reader: e.c}
	e.r.PodCIDRs = &podcidr.Allocator{Client: e.c, Reserved: func(context.Context) ([]netip.Prefix, error) { return nil, nil }}
	return e
}

func newSwitch(name string, mode edgev1.UpgradeMode, f func(*edgev1.EdgeNodeUpgradeSpec)) *edgev1.EdgeNodeUpgrade {
	return newUpgrade(name, func(s *edgev1.EdgeNodeUpgradeSpec) {
		s.Mode = mode
		s.SettleTime = &metav1.Duration{}
		if mode == edgev1.ModeRevert {
			s.Build, s.Versions = "", edgev1.Versions{}
		}
		if f != nil {
			f(s)
		}
	})
}

func named(names ...string) func(*edgev1.EdgeNodeUpgradeSpec) {
	return func(s *edgev1.EdgeNodeUpgradeSpec) { s.Nodes = names }
}

func (e *env) jobs() []batchv1.Job {
	e.t.Helper()
	var l batchv1.JobList
	if err := e.c.List(context.Background(), &l); err != nil {
		e.t.Fatal(err)
	}
	return l.Items
}

// kubelet plays another kubelet that has taken the node over, and the controller that follows it.
func (e *env) kubelet(name, version string) {
	e.t.Helper()
	n := e.node(name)
	e.update(n, func() {
		n.Status.NodeInfo.KubeletVersion = version
		setReady(n, true)
	})
	r := convert.NodeReconciler{Client: e.c}
	for range 2 {
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: name}}); err != nil {
			e.t.Fatal(err)
		}
	}
	if !strings.Contains(version, "kubeedge") {
		n = e.node(name)
		e.update(n, func() {
			nodes.SetAnnotation(n, edgev1.AnnotationVersion, nodes.Encode(edgev1.Versions{Kubelet: version, KubeAPI: newVersions.KubeAPI}))
		})
	}
}

// jobEnds plays the end of a node's Job, whose pod left a message.
func (e *env) jobEnds(node, message string) {
	e.t.Helper()
	jobs := e.jobs()
	for i := range jobs {
		j := &jobs[i]
		if j.Spec.Template.Spec.NodeName != node || len(j.Status.Conditions) > 0 {
			continue
		}
		c, code := batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}, int32(0)
		if message != "" {
			code = 1
			c.Type, c.Message = batchv1.JobFailed, "Job has reached the specified backoff limit"
		}
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: j.Name + "-x", Namespace: j.Namespace, Labels: j.Spec.Template.Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(j, batchv1.SchemeGroupVersion.WithKind("Job"))}},
			Spec: j.Spec.Template.Spec,
			Status: corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{{
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: message}}}}}}
		j.Status.Conditions = append(j.Status.Conditions, c)
		if err := e.c.Status().Update(context.Background(), j); err != nil {
			e.t.Fatal(err)
		}
		if err := e.c.Create(context.Background(), p); err != nil {
			e.t.Fatal(err)
		}
		return
	}
	e.t.Fatalf("%s has no Job", node)
}

func TestConvertAndRevertANode(t *testing.T) {
	core := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "core"}}
	setReady(core, true)
	native := edgeNode("native")
	native.Status.NodeInfo.KubeletVersion = "v1.34.2"
	u := newSwitch("to", edgev1.ModeConvert, named("a", "core", "gone"))
	e := newSwitchEnv(t, kubeEdgeNode("a"), kubeEdgeNode("b"), core, native, pod("app", "a", "ReplicaSet"), u)
	e.steps("to", 1)
	if !e.cordoned("a") || e.phase("a") != phaseDraining || len(e.jobs()) != 0 {
		t.Fatalf("phase %q, %d jobs", e.phase("a"), len(e.jobs()))
	}
	e.steps("to", 5) // drain, empty, taint, empty, Job
	if len(e.evicted) != 1 || e.phase("a") != phaseSwitching || len(e.jobs()) != 1 {
		t.Fatalf("evicted %v, phase %q, %d jobs", e.evicted, e.phase("a"), len(e.jobs()))
	}
	n := e.node("a")
	if !nodes.IsConversion(n) || nodes.IsEdge(n) || !nodes.HasTaint(n, defaultTaint.taint()) {
		t.Fatalf("not ready to be switched: %v %v", n.ObjectMeta, n.Spec.Taints)
	}
	e.update(n, func() { n.Status.NodeInfo.KubeletVersion = newVersions.Kubelet })
	e.steps("to", 1) // before the node has its label
	if f := failures(e.upgrade("to")); f["a"] != "" || e.phase("a") != phaseSwitching {
		t.Fatalf("phase %q, failures %v", e.phase("a"), f)
	}
	e.kubelet("a", newVersions.Kubelet)
	e.steps("to", 3)
	if e.phase("a") != phaseSwitching {
		t.Fatalf("phase %q while its Job may still go back", e.phase("a"))
	}
	e.jobEnds("a", "")
	e.steps("to", 6)
	n = e.node("a")
	if convert.Switching(n) || n.Labels[edgev1.LabelSwitch] != "" {
		t.Fatalf("the switch has not ended: %v", n.Labels)
	}
	if n.Labels[edgev1.LabelBuild] != "2027.01" || n.Labels["example.com/a"] != "b" || !nodes.IsEdge(n) || e.cordoned("a") || underMaintenance(n) {
		t.Fatalf("converted: %v %v", n.ObjectMeta, n.Spec)
	}
	if !nodes.HasTaint(n, &corev1.Taint{Key: edgev1.TaintPodCIDRPending, Effect: corev1.TaintEffectNoSchedule}) ||
		!nodes.HasTaint(n, &corev1.Taint{Key: edgev1.LabelEdgeRole, Effect: corev1.TaintEffectNoSchedule}) {
		t.Errorf("taints %v are not those of a new node", n.Spec.Taints)
	}
	st := e.upgrade("to").Status
	if f := failures(e.upgrade("to")); st.Upgraded != 1 || st.Nodes != 3 || f["core"] != "not a KubeEdge node" || f["gone"] != "node not found" {
		t.Fatalf("status %+v", st)
	}
	if c := e.complete("to"); c.Status != metav1.ConditionTrue || !strings.HasPrefix(c.Message, "1 of 3 nodes converted") {
		t.Errorf("condition %+v", c)
	}
	if b := e.node("b"); nodes.IsConversion(b) || b.Spec.Unschedulable {
		t.Error("an unnamed node was touched")
	}

	if err := e.c.Create(t.Context(), newSwitch("back", edgev1.ModeRevert, named("a", "native"))); err != nil {
		t.Fatal(err)
	}
	e.steps("back", 6)
	if e.phase("a") != phaseSwitching || len(e.jobs()) != 2 {
		t.Fatalf("phase %q, %d jobs", e.phase("a"), len(e.jobs()))
	}
	e.kubelet("a", kubeEdgeVersion)
	e.jobEnds("a", "")
	e.steps("back", 6)
	n = e.node("a")
	want := kubeEdgeNode("a")
	if nodes.Encode(n.Labels) != nodes.Encode(want.Labels) || len(n.Annotations) != 0 || len(n.Spec.Taints) != 0 || e.cordoned("a") {
		t.Fatalf("after the revert: %v %v", n.ObjectMeta, n.Spec)
	}
	if f := failures(e.upgrade("back")); f["native"] != "not converted from KubeEdge" || e.upgrade("back").Status.Upgraded != 1 {
		t.Errorf("failures %v", f)
	}
}

func TestConvertByGroups(t *testing.T) {
	u := newSwitch("u", edgev1.ModeConvert, func(s *edgev1.EdgeNodeUpgradeSpec) {
		s.Groups = []edgev1.UpgradeGroup{{Selector: "country=NL", Concurrency: ptr.To[int32](2)}}
	})
	e := newSwitchEnv(t, kubeEdgeNode("a", "country", "NL"), kubeEdgeNode("b", "country", "NL"), kubeEdgeNode("c", "country", "NL"), kubeEdgeNode("d"), u)
	e.steps("u", 1)
	if !e.cordoned("a") || !e.cordoned("b") || e.cordoned("c") || e.cordoned("d") {
		t.Fatal("not two of the group, or one outside of it")
	}
	if st := e.upgrade("u").Status; st.Nodes != 3 || st.InProgress != 2 {
		t.Errorf("status %+v", st)
	}
}

func TestConcurrencyOfNamedNodes(t *testing.T) {
	u := newSwitch("u", edgev1.ModeConvert, func(s *edgev1.EdgeNodeUpgradeSpec) {
		s.Nodes, s.Concurrency = []string{"a", "b", "c"}, ptr.To[int32](2)
	})
	e := newSwitchEnv(t, kubeEdgeNode("a"), kubeEdgeNode("b"), kubeEdgeNode("c"), u)
	e.steps("u", 1)
	if st := e.upgrade("u").Status; st.InProgress != 2 {
		t.Errorf("status %+v", st)
	}
}

func TestSwitchFailures(t *testing.T) {
	setup := func(t *testing.T) *env {
		e := newSwitchEnv(t, kubeEdgeNode("a"), kubeEdgeNode("b"), newSwitch("u", edgev1.ModeConvert, named("a", "b")))
		e.steps("u", 5)
		if e.phase("a") != phaseSwitching || len(e.jobs()) != 1 {
			t.Fatalf("phase %q", e.phase("a"))
		}
		return e
	}
	t.Run("the script went back", func(t *testing.T) {
		e := setup(t)
		e.jobEnds("a", "failed: this host cannot join: no route")
		e.steps("u", 3)
		f := failures(e.upgrade("u"))
		if f["a"] != "this host cannot join: no route" || !strings.Contains(f["b"], "not converted: a failed") {
			t.Errorf("failures %v", f)
		}
		if n := e.node("a"); n.Spec.Unschedulable || underMaintenance(n) || nodes.IsEdge(n) {
			t.Errorf("the node is not as before: %v %v", n.ObjectMeta, n.Spec)
		}
	})
	t.Run("the pod was killed", func(t *testing.T) {
		e := setup(t)
		e.jobEnds("a", "killed")
		e.steps("u", 3)
		if e.phase("a") != phaseSwitching {
			t.Fatalf("phase %q: the switch goes on without the pod", e.phase("a"))
		}
		e.kubelet("a", newVersions.Kubelet)
		e.steps("u", 5)
		if n := e.node("a"); !nodes.IsEdge(n) || n.Spec.Unschedulable || len(failures(e.upgrade("u"))) > 0 {
			t.Errorf("not converted: %v", failures(e.upgrade("u")))
		}
	})
	t.Run("time is up", func(t *testing.T) {
		e := setup(t)
		e.clk.Step(21 * time.Minute)
		e.steps("u", 2)
		if f := failures(e.upgrade("u")); !strings.HasPrefix(f["a"], "not Ready as a 2k8s-edge node within 20m0s: its Job has no pod yet") {
			t.Errorf("failures %v", f)
		}
		// The host may still get there: then the Node follows.
		e.kubelet("a", newVersions.Kubelet)
		if n := e.node("a"); !nodes.IsEdge(n) {
			t.Error("the late switch is not noticed")
		}
	})
	t.Run("the Job stays although the node is there", func(t *testing.T) {
		e := setup(t)
		e.kubelet("a", newVersions.Kubelet)
		e.clk.Step(21 * time.Minute)
		e.steps("u", 1)
		if f := failures(e.upgrade("u")); len(f) > 0 {
			t.Errorf("failures %v", f)
		}
	})
	t.Run("the upgrade is stopped", func(t *testing.T) {
		e := setup(t)
		u := e.upgrade("u")
		e.update(u, func() { u.Spec.Stop = true })
		e.steps("u", 2)
		if e.phase("a") != phaseSwitching || !strings.Contains(failures(e.upgrade("u"))["b"], "stopped") {
			t.Errorf("phase %q, failures %v", e.phase("a"), failures(e.upgrade("u")))
		}
	})
}

func TestConversionWaits(t *testing.T) {
	down := kubeEdgeNode("down")
	setReady(down, false)
	noZone := kubeEdgeNode("no-zone", edgev1.LabelSite, "berlin")
	noSite := kubeEdgeNode("no-site", "apps.kubeedge.io/belonging-to", "berlin", corev1.LabelTopologyZone, "berlin")
	e := newSwitchEnv(t, down, noZone, noSite, kubeEdgeNode("a.b"), newSwitch("u", edgev1.ModeConvert, named("down", "no-zone", "no-site")),
		newSwitch("dots", edgev1.ModeConvert, named("a.b")))
	e.steps("dots", 1)
	if f := failures(e.upgrade("dots")); !strings.Contains(f["a.b"], "one lower-case DNS label") {
		t.Errorf("failures %v", f)
	}
	e.steps("u", 1)
	if p := e.upgrade("u").Status.Pending; len(p) != 3 {
		t.Errorf("pending %v", p)
	}
	for _, n := range []string{"down", "no-zone", "no-site"} {
		if e.cordoned(n) {
			t.Errorf("%s was started", n)
		}
	}
}

func TestConversionRefused(t *testing.T) {
	reason := func(e *env) string {
		e.steps("u", 1)
		if c := meta.FindStatusCondition(e.upgrade("u").Status.Conditions, edgev1.UpgradeInvalid); c != nil {
			return c.Reason
		}
		return ""
	}
	u := func() *edgev1.EdgeNodeUpgrade { return newSwitch("u", edgev1.ModeConvert, named("a")) }
	if got := reason(newEnv(t, kubeEdgeNode("a"), u(), settings())); got != edgev1.ReasonNoKubeEdge {
		t.Errorf("without KubeEdge: %q", got)
	}
	e := newSwitchEnv(t, kubeEdgeNode("a"), u())
	if err := e.c.Delete(t.Context(), settings()); err != nil {
		t.Fatal(err)
	}
	if got := reason(e); got != edgev1.ReasonNotConfigured {
		t.Errorf("without settings: %q", got)
	}
	short := u()
	short.Spec.NodeTimeout = &metav1.Duration{Duration: 5 * time.Minute}
	if got := reason(newSwitchEnv(t, kubeEdgeNode("a"), short)); got != edgev1.ReasonNotConfigured {
		t.Errorf("with too short a nodeTimeout: %q", got)
	}
	wrong := settings()
	wrong.Data["hub-url"] = "https://hub.example"
	e = newEnv(t, kubeEdgeNode("a"), newSwitch("u", edgev1.ModeRevert, named("a")), wrong)
	e.r.Convert = &convert.Jobs{Client: e.c, Reader: e.c}
	if got := reason(e); got != "" {
		t.Errorf("a revert that needs only the image: %q", got)
	}
}

// TestUpgradeBesideConversion: an upgrade of all nodes and a conversion do not refuse each other,
// and a node that changes sides is left to the one that works on it.
func TestUpgradeBesideConversion(t *testing.T) {
	e := newSwitchEnv(t, kubeEdgeNode("a"), edgeNode("z"), newSwitch("to", edgev1.ModeConvert, named("a")))
	e.steps("to", 5)
	e.kubelet("a", newVersions.Kubelet)
	if err := e.c.Create(t.Context(), newUpgrade("all", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Versions.KubeAPI = "0.9.1" })); err != nil {
		t.Fatal(err)
	}
	e.steps("all", 1)
	if e.phase("z") == "" || readRecord(e.node("a")).Upgrade != "to" {
		t.Fatalf("z: %q, a: %+v", e.phase("z"), readRecord(e.node("a")))
	}
	// A revert of a node in an active upgrade does conflict.
	if err := e.c.Create(t.Context(), newSwitch("back", edgev1.ModeRevert, named("a"))); err != nil {
		t.Fatal(err)
	}
	e.steps("back", 1)
	if !meta.IsStatusConditionTrue(e.upgrade("back").Status.Conditions, edgev1.UpgradeInvalid) {
		t.Error("the revert was not refused")
	}
}

func TestCount(t *testing.T) {
	e := newSwitchEnv(t, kubeEdgeNode("a"), kubeEdgeNode("b"), edgeNode("z"), newSwitch("to", edgev1.ModeConvert, named("a", "b")))
	r := &CountReconciler{Client: e.c, Reader: e.c, Clock: e.clk, Period: 5 * time.Minute}
	count := func() map[string]string {
		t.Helper()
		if _, err := r.Reconcile(t.Context(), ctrl.Request{}); err != nil {
			t.Fatal(err)
		}
		var cm corev1.ConfigMap
		if err := e.c.Get(t.Context(), client.ObjectKey{Namespace: edgev1.Namespace, Name: CountName}, &cm); err != nil {
			t.Fatal(err)
		}
		return cm.Data
	}
	if d := count(); d["count"] != "2" || d["nodes"] != "a\nb" || d["noneSince"] != "" || d["checked"] == "" {
		t.Fatalf("%v", d)
	}
	e.steps("to", 5)
	e.kubelet("a", newVersions.Kubelet)
	if d := count(); d["count"] != "2" {
		t.Errorf("a node whose switch may still go back does not count: %v", d)
	}
	e.jobEnds("a", "")
	e.steps("to", 12)
	e.kubelet("b", newVersions.Kubelet)
	e.jobEnds("b", "")
	e.steps("to", 6)
	d := count()
	if d["count"] != "0" || d["noneSince"] == "" || d["nodes"] != "" {
		t.Fatalf("%v", d)
	}
	e.clk.Step(6 * time.Minute)
	if later := count(); later["noneSince"] != d["noneSince"] || later["checked"] == d["checked"] {
		t.Errorf("%v, then %v", d, later)
	}
}

// TestSelectorThatTheSwitchChanges: a node that no group selects any more is still finished.
func TestSelectorThatTheSwitchChanges(t *testing.T) {
	u := newSwitch("u", edgev1.ModeConvert, func(s *edgev1.EdgeNodeUpgradeSpec) {
		s.Groups = []edgev1.UpgradeGroup{{Selector: edgev1.LabelEdgeAgent + "!=2k8s-edge"}}
	})
	e := newSwitchEnv(t, kubeEdgeNode("a"), kubeEdgeNode("b"), u)
	e.steps("u", 5)
	e.kubelet("a", newVersions.Kubelet)
	e.steps("u", 2)
	if e.phase("a") != phaseSwitching || e.phase("b") != "" {
		t.Fatalf("phases %q, %q", e.phase("a"), e.phase("b"))
	}
	e.jobEnds("a", "")
	e.steps("u", 4)
	if n := e.node("a"); n.Spec.Unschedulable || underMaintenance(n) || e.phase("b") == "" {
		t.Errorf("%v %v, b: %q", n.Annotations, n.Spec, e.phase("b"))
	}
}

// TestKubeEdgeGoesAtTheEnd: what is left to do for a switched node needs neither settings nor KubeEdge.
func TestKubeEdgeGoesAtTheEnd(t *testing.T) {
	e := newSwitchEnv(t, kubeEdgeNode("a"), kubeEdgeNode("b"), newSwitch("u", edgev1.ModeConvert, named("a", "b")), daemonPod("app", "a", true))
	e.steps("u", 3)
	e.deletePods("app")
	e.steps("u", 3)
	e.kubelet("a", newVersions.Kubelet)
	e.jobEnds("a", "")
	e.steps("u", 1)
	if e.phase("a") != phaseReturning {
		t.Fatalf("phase %q", e.phase("a"))
	}
	e.r.Convert = nil
	if err := e.c.Create(t.Context(), daemonPod("app", "a", true)); err != nil {
		t.Fatal(err)
	}
	e.steps("u", 4)
	if n := e.node("a"); n.Spec.Unschedulable || underMaintenance(n) || e.phase("b") != "" {
		t.Errorf("%v %v, b: %q", n.Annotations, n.Spec, e.phase("b"))
	}
	if !strings.Contains(e.events(), "needs a cluster with KubeEdge") {
		t.Error("nothing says why b does not start")
	}
}

// TestSettingsBreak: a node that waits for them fails in the end, and gets its DaemonSets back.
func TestSettingsBreak(t *testing.T) {
	e := newSwitchEnv(t, kubeEdgeNode("a"), newSwitch("u", edgev1.ModeConvert, named("a")), daemonPod("app", "a", true))
	e.steps("u", 3)
	if err := e.c.Delete(t.Context(), settings()); err != nil {
		t.Fatal(err)
	}
	e.deletePods("app")
	e.steps("u", 1)
	if e.phase("a") != phaseClearing {
		t.Fatalf("phase %q", e.phase("a"))
	}
	e.clk.Step(11 * time.Minute)
	e.steps("u", 1)
	if n := e.node("a"); !strings.Contains(failures(e.upgrade("u"))["a"], "does not exist") || n.Spec.Unschedulable || underMaintenance(n) {
		t.Errorf("failures %v, %v %v", failures(e.upgrade("u")), n.Annotations, n.Spec)
	}
}

// TestNoTokenForAConvertedNode: a node can write its record and its kubelet's version itself.
func TestNoTokenForAConvertedNode(t *testing.T) {
	converted := kubeEdgeNode("a")
	(&convert.Settings{}).Prepare(converted)
	convert.Settle(converted)
	e := newSwitchEnv(t, converted, newSwitch("u", edgev1.ModeConvert, named("a")))
	e.steps("u", 6)
	if f := failures(e.upgrade("u")); !strings.Contains(f["a"], "without a revert") || len(e.jobs()) != 0 {
		t.Errorf("failures %v, %d jobs", f, len(e.jobs()))
	}

	forged := converted.DeepCopy()
	forged.Status.NodeInfo.KubeletVersion = newVersions.Kubelet
	forged.Labels[edgev1.LabelEdgeAgent] = edgev1.EdgeAgent2k8sEdge
	nodes.SetAnnotation(forged, edgev1.AnnotationUpgrade, nodes.Encode(nodeRecord{Upgrade: "u", UID: newSwitch("u", edgev1.ModeConvert, nil).UID, Phase: phaseClearing, Since: metav1.Now()}))
	e = newSwitchEnv(t, forged, newSwitch("u", edgev1.ModeConvert, named("a")))
	e.steps("u", 4)
	if n := e.node("a"); convert.Switching(n) || len(e.jobs()) != 0 || e.phase("a") != "" {
		t.Errorf("%v, %d jobs", n.ObjectMeta, len(e.jobs()))
	}
}

// TestConvertedNodeInAnUpgrade counts as converted, whatever else works on it.
func TestConvertedNodeInAnUpgrade(t *testing.T) {
	z := edgeNode("z")
	other := newUpgrade("all", func(s *edgev1.EdgeNodeUpgradeSpec) { s.Versions.KubeAPI = "0.9.1" })
	e := newSwitchEnv(t, z, other)
	e.steps("all", 1)
	if err := e.c.Create(t.Context(), newSwitch("to", edgev1.ModeConvert, named("z"))); err != nil {
		t.Fatal(err)
	}
	e.steps("to", 1)
	if st := e.upgrade("to").Status; st.Upgraded != 1 || len(st.Pending) != 0 || readRecord(e.node("z")).Upgrade != "all" {
		t.Errorf("status %+v", st)
	}
}

func TestFailedRevert(t *testing.T) {
	converted := edgeNode("a")
	(&convert.Settings{}).Prepare(converted)
	convert.Settle(converted)
	native := kubeEdgeNode("native")
	native.Labels[edgev1.LabelEdgeAgent] = edgev1.EdgeAgent2k8sEdge
	e := newSwitchEnv(t, converted, native, newSwitch("u", edgev1.ModeRevert, named("a")), newSwitch("v", edgev1.ModeRevert, named("native")))
	e.steps("u", 5)
	if n := e.node("a"); !convert.Switching(n) || !needsKubeEdge(n, e.clk.Now()) {
		t.Fatalf("%v", n.Labels)
	}
	e.jobEnds("a", "failed: x")
	e.steps("u", 1)
	if n := e.node("a"); convert.Switching(n) || needsKubeEdge(n, e.clk.Now()) || !nodes.IsConversion(n) || failures(e.upgrade("u"))["a"] != "x" {
		t.Errorf("%v, %v", n.Labels, failures(e.upgrade("u")))
	}
	e.steps("v", 1)
	if f := failures(e.upgrade("v")); f["native"] != "not converted from KubeEdge" {
		t.Errorf("failures %v", f)
	}
}

// TestKilledSwitch: the next upgrade touches the node only once its host has decided.
func TestKilledSwitch(t *testing.T) {
	e := newSwitchEnv(t, kubeEdgeNode("a"), kubeEdgeNode("b"), newSwitch("u", edgev1.ModeConvert, named("a")))
	e.steps("u", 5)
	if err := e.c.Delete(t.Context(), e.upgrade("u")); err != nil {
		t.Fatal(err)
	}
	if err := e.c.Create(t.Context(), newSwitch("v", edgev1.ModeConvert, named("a", "b"))); err != nil {
		t.Fatal(err)
	}
	e.steps("v", 3)
	if n := e.node("a"); switchOf(n) != "uid-u" || !e.cordoned("a") || e.cordoned("b") {
		t.Fatalf("taken over from a host at work: %v", n.Labels)
	}
	e.kubelet("a", newVersions.Kubelet)
	e.steps("v", 3)
	if n := e.node("a"); !convert.Switching(n) || switchOf(n) != "uid-u" || e.cordoned("b") {
		t.Fatalf("settled too early: %v", n.Labels)
	}
	e.clk.Step(21 * time.Minute)
	e.steps("v", 2)
	if n := e.node("a"); convert.Switching(n) || switchOf(n) != "" || e.cordoned("a") || e.upgrade("v").Status.Upgraded != 1 {
		t.Errorf("%v, %+v", n.Labels, e.upgrade("v").Status)
	}
}

// TestDeadlineIsTheHubs: a node cannot make its token live longer.
func TestDeadlineIsTheHubs(t *testing.T) {
	e := newSwitchEnv(t, kubeEdgeNode("a"), newSwitch("u", edgev1.ModeConvert, named("a")))
	e.steps("u", 4)
	n := e.node("a")
	if e.phase("a") != phaseSwitching || len(e.jobs()) != 0 {
		t.Fatalf("phase %q, %d jobs", e.phase("a"), len(e.jobs()))
	}
	e.update(n, func() {
		rec := readRecord(n)
		rec.Since = metav1.NewTime(e.clk.Now().AddDate(5, 0, 0))
		n.Annotations[edgev1.AnnotationUpgrade] = nodes.Encode(rec)
	})
	e.steps("u", 1)
	if jobs := e.jobs(); len(jobs) != 1 || *jobs[0].Spec.ActiveDeadlineSeconds > 1200 {
		t.Fatalf("%d jobs", len(jobs))
	}
	e.clk.Step(21 * time.Minute)
	e.steps("u", 1)
	if f := failures(e.upgrade("u")); !strings.HasPrefix(f["a"], notReadyAs) {
		t.Errorf("failures %v", f)
	}
}
