package upgrade

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/controllertest"
	"github.com/2youio/2k8s-edge/internal/controller/hoststep"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

var (
	oldVersions = edgev1.Versions{Kubelet: "v1.33.0", KubeAPI: "0.8.0"}
	newVersions = edgev1.Versions{Kubelet: "v1.34.2", KubeAPI: "0.9.0"}
	epoch       = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
)

type env struct {
	t   *testing.T
	c   client.Client
	clk *clocktesting.FakeClock
	tun controllertest.Down
	rec *events.FakeRecorder

	blocked map[string]bool // pods a PodDisruptionBudget protects
	evicted []string
	r       *Reconciler
}

func newEnv(t *testing.T, objs ...client.Object) *env {
	t.Helper()
	e := &env{t: t, clk: clocktesting.NewFakeClock(epoch), tun: controllertest.Down{},
		rec: events.NewFakeRecorder(1000), blocked: map[string]bool{}}
	e.c = fake.NewClientBuilder().WithScheme(nodes.Scheme()).WithObjects(objs...).
		WithStatusSubresource(&edgev1.EdgeNodeUpgrade{}).
		WithIndex(&corev1.Pod{}, podNodeField, func(o client.Object) []string { return []string{o.(*corev1.Pod).Spec.NodeName} }).
		WithInterceptorFuncs(interceptor.Funcs{SubResourceCreate: e.evict}).Build()
	e.r = &Reconciler{Client: e.c, Pods: e.c, Clock: e.clk, Tunnels: e.tun, Recorder: e.rec,
		HostStep: &hoststep.Jobs{Client: e.c, Reader: e.c}, Poll: 5 * time.Second, PendingPoll: 30 * time.Second}
	return e
}

func (e *env) evict(ctx context.Context, c client.Client, sub string, o, ev client.Object, _ ...client.SubResourceCreateOption) error {
	if _, ok := ev.(*policyv1.Eviction); !ok || sub != "eviction" {
		return fmt.Errorf("unexpected %T for %s", ev, sub)
	}
	if e.blocked[o.GetName()] {
		return apierrors.NewTooManyRequests("disruption budget", 10)
	}
	e.evicted = append(e.evicted, o.GetName())
	return c.Delete(ctx, o)
}

func (e *env) reconcile(name string) ctrl.Result {
	e.t.Helper()
	res, err := e.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
	if err != nil {
		e.t.Fatalf("reconcile %s: %v", name, err)
	}
	return res
}

// steps reconciles n times, moving the clock 5s each time.
func (e *env) steps(name string, n int) {
	e.t.Helper()
	for i := 0; i < n; i++ {
		e.reconcile(name)
		e.clk.Step(5 * time.Second)
	}
}

func (e *env) node(name string) *corev1.Node {
	e.t.Helper()
	var n corev1.Node
	if err := e.c.Get(context.Background(), client.ObjectKey{Name: name}, &n); err != nil {
		e.t.Fatal(err)
	}
	return &n
}

func (e *env) upgrade(name string) *edgev1.EdgeNodeUpgrade {
	e.t.Helper()
	var u edgev1.EdgeNodeUpgrade
	if err := e.c.Get(context.Background(), client.ObjectKey{Name: name}, &u); err != nil {
		e.t.Fatal(err)
	}
	return &u
}

func (e *env) update(o client.Object, f func()) {
	e.t.Helper()
	if err := e.c.Get(context.Background(), client.ObjectKeyFromObject(o), o); err != nil {
		e.t.Fatal(err)
	}
	f()
	n, isNode := o.(*corev1.Node)
	var st corev1.NodeStatus
	if isNode {
		st = *n.Status.DeepCopy()
	}
	if err := e.c.Update(context.Background(), o); err != nil {
		e.t.Fatal(err)
	}
	if isNode { // the fake client keeps status apart, as the apiserver does
		n.Status = st
		if err := e.c.Status().Update(context.Background(), n); err != nil {
			e.t.Fatal(err)
		}
	}
}

// agent plays the node agent: it reports the node's target versions and Ready.
func (e *env) agent(name string) {
	e.t.Helper()
	n := e.node(name)
	tgt, ok := nodes.Decode[edgev1.Target](n, edgev1.AnnotationTargetVersion)
	if !ok {
		e.t.Fatalf("%s has no target", name)
	}
	e.update(n, func() {
		n.Annotations[edgev1.AnnotationVersion] = nodes.Encode(tgt.Versions)
		setReady(n, true)
	})
}

// agentFails plays an agent that rolled back the node's target.
func (e *env) agentFails(name, reason, msg string) {
	e.t.Helper()
	n := e.node(name)
	e.update(n, func() {
		n.Annotations[edgev1.AnnotationFailedTarget] = n.Annotations[edgev1.AnnotationTargetVersion]
		n.Status.Conditions = append(n.Status.Conditions, corev1.NodeCondition{
			Type: edgev1.ConditionEdgeSoftwareCurrent, Status: corev1.ConditionFalse, Reason: reason, Message: msg})
	})
}

func (e *env) setReady(name string, ready bool) {
	n := e.node(name)
	e.update(n, func() { setReady(n, ready) })
}

func setReady(n *corev1.Node, ready bool) {
	s := corev1.ConditionFalse
	if ready {
		s = corev1.ConditionTrue
	}
	if c := nodes.Condition(n, corev1.NodeReady); c != nil {
		c.Status = s
		return
	}
	n.Status.Conditions = append(n.Status.Conditions, corev1.NodeCondition{Type: corev1.NodeReady, Status: s})
}

func (e *env) events() string {
	var out []string
	for {
		select {
		case ev := <-e.rec.Events:
			out = append(out, ev)
		default:
			return strings.Join(out, "\n")
		}
	}
}

func edgeNode(name string, labels ...string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name,
		Labels:      map[string]string{edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge, edgev1.LabelBuild: "2026.12"},
		Annotations: map[string]string{edgev1.AnnotationVersion: nodes.Encode(oldVersions)}}}
	for i := 0; i+1 < len(labels); i += 2 {
		n.Labels[labels[i]] = labels[i+1]
	}
	setReady(n, true)
	return n
}

func newUpgrade(name string, f func(*edgev1.EdgeNodeUpgradeSpec)) *edgev1.EdgeNodeUpgrade {
	u := &edgev1.EdgeNodeUpgrade{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name),
		CreationTimestamp: metav1.NewTime(epoch)},
		Spec: edgev1.EdgeNodeUpgradeSpec{Build: "2027.01", Versions: newVersions}}
	if f != nil {
		f(&u.Spec)
	}
	return u
}

func groups(sels ...string) []edgev1.UpgradeGroup {
	var g []edgev1.UpgradeGroup
	for _, s := range sels {
		g = append(g, edgev1.UpgradeGroup{Selector: s})
	}
	return g
}

func pod(name, node string, owner string) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: corev1.PodSpec{NodeName: node}}
	if owner != "" {
		p.OwnerReferences = []metav1.OwnerReference{{APIVersion: appsv1.SchemeGroupVersion.String(), Kind: owner,
			Name: "owner", UID: "owner-uid", Controller: ptr.To(true)}}
	}
	return p
}

// phase returns the phase the upgrade recorded on a node, or "".
func (e *env) phase(name string) string {
	return readRecord(e.node(name)).Phase
}

func (e *env) cordoned(name string) bool { return e.node(name).Spec.Unschedulable }

func (e *env) complete(name string) *metav1.Condition {
	return meta.FindStatusCondition(e.upgrade(name).Status.Conditions, edgev1.UpgradeComplete)
}

func failures(u *edgev1.EdgeNodeUpgrade) map[string]string {
	m := map[string]string{}
	for _, f := range u.Status.Failed {
		m[f.Node] = f.Reason
	}
	return m
}

func updateEvent(o, n client.Object) event.UpdateEvent {
	return event.UpdateEvent{ObjectOld: o, ObjectNew: n}
}
