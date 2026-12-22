package upgrade

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// hubEnv has each pass done by another hub, whose calls to the apiserver can fail.
type hubEnv struct {
	*renewEnv
	direct client.Client
	// again is when the last pass wants the next one.
	again time.Duration
	// before and after, if set, are called with each call, such as "patch Node", and can make it fail.
	before, after func(call string) error
}

func newHubEnv(t *testing.T, objs ...client.Object) *hubEnv {
	e := &hubEnv{renewEnv: newRenewEnv(t, objs...)}
	e.direct = e.c
	return e
}

func (e *hubEnv) call(verb string, o any, f func() error) error {
	call := verb + " " + strings.TrimPrefix(fmt.Sprintf("%T", o)[strings.LastIndex(fmt.Sprintf("%T", o), ".")+1:], "*")
	if e.before != nil {
		if err := e.before(call); err != nil {
			return err
		}
	}
	if err := f(); err != nil {
		return err
	}
	if e.after != nil {
		return e.after(call)
	}
	return nil
}

// pass has a new hub do one pass.
func (e *hubEnv) pass(name string) error {
	reserved := e.r.PodCIDRs.Reserved
	e.c = interceptor.NewClient(e.direct.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			return e.call("get", o, func() error { return c.Get(ctx, k, o, opts...) })
		},
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			return e.call("list", l, func() error { return c.List(ctx, l, opts...) })
		},
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			return e.call("create", o, func() error { return c.Create(ctx, o, opts...) })
		},
		Delete: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.DeleteOption) error {
			return e.call("delete", o, func() error { return c.Delete(ctx, o, opts...) })
		},
		Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
			return e.call("patch", o, func() error { return c.Patch(ctx, o, p, opts...) })
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, o client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			return e.call("patch "+sub, o, func() error { return c.SubResource(sub).Patch(ctx, o, p, opts...) })
		},
	})
	e.r = &Reconciler{Clock: e.clk, Tunnels: e.tun, Recorder: e.rec, HostStep: e.r.HostStep, Poll: e.r.Poll, PendingPoll: e.r.PendingPoll, PodCIDRs: e.r.PodCIDRs}
	e.hub()
	e.r.PodCIDRs.Reserved = reserved
	res, err := e.r.Reconcile(e.t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
	e.c, e.again = e.direct, res.RequeueAfter
	return err
}

// until has passes done, every so often, until done or the time is over.
func (e *hubEnv) until(name string, every, limit time.Duration, done func() bool) bool {
	e.t.Helper()
	for end := e.clk.Now().Add(limit); !e.clk.Now().After(end); e.clk.Step(every) {
		if err := e.pass(name); err != nil {
			e.t.Fatal(err)
		}
		if done() {
			return true
		}
	}
	return false
}

// refuses has the apiserver refuse some calls.
func refuses(calls ...string) func(string) error {
	return func(call string) error {
		if slices.Contains(calls, call) {
			return errors.New("refused: " + call)
		}
		return nil
	}
}

// TestEveryWaitEnds: whatever does not come, or is refused, in whatever state: the status says it, the
// node fails in time and, once the apiserver takes it, is left as before. No hub does more than one pass.
func TestEveryWaitEnds(t *testing.T) {
	const drain, switched = 10 * time.Minute, 20 * time.Minute // the defaults, by which the nodes fail
	in := func(phase string) func(*hubEnv) bool {
		return func(e *hubEnv) bool { return e.phase("a") == phase }
	}
	noNode := func(e *hubEnv) bool {
		return apierrors.IsNotFound(e.direct.Get(e.t.Context(), client.ObjectKey{Name: "a"}, &corev1.Node{}))
	}
	for name, c := range map[string]struct {
		objs   []client.Object
		cidr   bool                 // the node needs another podCIDR
		from   func(*hubEnv) bool   // the state in which it begins
		wrong  func(string) error   // what the apiserver does from then on
		play   func(*hubEnv)        // what else happens then
		limit  time.Duration        // from then on
		every  time.Duration        // between passes
		says   string               // the message of Complete meanwhile
		reason string               // of the failure
		then   func(*hubEnv) string // what is wrong in the end
	}{
		"start: the Node cannot be written": {wrong: refuses("patch Node"), limit: switched, says: "a: its Node cannot be changed: refused", reason: "refused: patch Node"},
		"start: no pods":                    {wrong: refuses("list PodList"), limit: switched, says: "a: refused: list PodList", reason: "refused: list PodList"},
		"start: no range":                   {cidr: true, wrong: refuses("get Site", "list SiteList"), limit: switched, says: "a: ", reason: "refused"},
		"drain: a pod stays": {objs: []client.Object{pod("app", "a", "ReplicaSet")}, from: in(phaseDraining), play: func(e *hubEnv) { e.blocked["app"] = true },
			limit: drain, says: "a: drain: waits for default/app", reason: "pods left after 10m0s: default/app"},
		"drain: no pods":                    {from: in(phaseDraining), wrong: refuses("list PodList"), limit: switched, says: "a: refused", reason: "refused: list PodList"},
		"drain: the Node cannot be written": {from: in(phaseDraining), wrong: refuses("patch Node"), limit: switched, says: "a: its Node cannot be changed", reason: "refused: patch Node"},
		"maintenance: a pod stays": {objs: []client.Object{daemonPod("agent", "a", true)}, from: in(phaseClearing),
			limit: drain, says: "a: maintenance: waits for default/agent", reason: "pods left after 10m0s: default/agent"},
		"maintenance: no pods":                    {from: in(phaseClearing), wrong: refuses("list PodList"), limit: switched, says: "a: refused", reason: "refused: list PodList"},
		"maintenance: the Node cannot be written": {from: in(phaseClearing), wrong: refuses("patch Node"), limit: switched, says: "a: its Node cannot be changed", reason: "refused: patch Node"},
		"maintenance: no settings":                {from: in(phaseClearing), wrong: refuses("get ConfigMap"), limit: drain, says: "refused: get ConfigMap", reason: "refused: get ConfigMap"},
		"maintenance: not Ready": {from: func(e *hubEnv) bool { return nodes.HasTaint(e.node("a"), defaultTaint.taint()) }, cidr: true, play: func(e *hubEnv) { e.setReady("a", false) }, limit: drain,
			says: "a: maintenance: the node is not Ready", reason: "the node is not Ready"},
		"new Node: the old one cannot be deleted": {cidr: true, from: in(phaseClearing), wrong: refuses("delete Node"), limit: switched,
			says: "a: refused: delete Node", reason: "it has no new Node within 20m0s: refused: delete Node", then: func(e *hubEnv) string {
				if n := e.node("a"); n.UID != "old-a" || n.Spec.PodCIDR != clusterCIDR {
					return "not the old Node"
				}
				return ""
			}},
		"new Node: it cannot be made": {cidr: true, from: in(phaseClearing), wrong: refuses("create Node"), limit: switched, every: 4 * time.Minute,
			says: "a: node a is deleted, and not made anew yet: refused", reason: "it has no new Node within 20m0s", then: func(e *hubEnv) string {
				if n := e.node("a"); n.UID == "old-a" || n.Spec.PodCIDR == clusterCIDR || n.Labels["example.com/kept"] != "yes" {
					return "no new Node"
				}
				return ""
			}},
		"new Node: KubeEdge does not forget the old one": {cidr: true, objs: []client.Object{syncNote("a.old-a")}, from: noNode, limit: switched, every: 7 * time.Minute,
			says: "a: its old Node is deleted", reason: "ClusterObjectSync", then: func(e *hubEnv) string {
				if n := e.node("a"); n.UID == "old-a" {
					return "no new Node"
				}
				return ""
			}},
		"switch: no Job": {from: in(phaseSwitching), wrong: refuses("create Job"), limit: switched, says: "a: its Job: refused",
			reason: "its Job could not be made within 20m0s: its Job: refused: create Job"},
		"switch: no settings":         {from: in(phaseSwitching), wrong: refuses("get ConfigMap"), limit: switched, says: "refused: get ConfigMap", reason: "could not be made within"},
		"switch: no pod":              {from: atWork, limit: switched, says: "a: its Job has no pod yet", reason: "not Ready as a 2k8s-edge node within 20m0s: its Job has no pod yet"},
		"switch: the Job is not read": {from: atWork, wrong: refuses("get Job"), limit: switched, says: "a: its Job: refused: get Job", reason: "within 20m0s: refused: get Job"},
		"switch: the Job is gone": {from: atWork, play: func(e *hubEnv) {
			j := e.jobs()[0]
			if err := e.direct.Delete(e.t.Context(), &j); err != nil {
				e.t.Fatal(err)
			}
		}, limit: switched, says: "a: its Job has ended; the node is not Ready yet", reason: "not Ready as a 2k8s-edge node within 20m0s"},
		"switch: the Job cannot be noted": {from: in(phaseSwitching), wrong: refuses("patch Node"), limit: switched, says: "a: its Node cannot be changed", reason: "within 20m0s: its Job has no pod yet"},
		"return: a DaemonSet": {objs: []client.Object{daemonPod("agent", "a", true)}, from: returning,
			play: func(e *hubEnv) {
				if err := e.direct.Create(e.t.Context(), daemonPod("agent", "a", false)); err != nil {
					e.t.Fatal(err)
				}
			},
			limit: switched, says: "a: converted; waits for DaemonSets default/agent", reason: "converted, but not Ready again within 20m0s: DaemonSets default/agent"},
		"return: no pods": {objs: []client.Object{daemonPod("agent", "a", true)}, from: returning, wrong: refuses("list PodList"),
			limit: switched, says: "a: refused", reason: "refused: list PodList"},
		"end: the Node cannot be written": {from: func(e *hubEnv) bool { return atWork(e) && e.switches() }, wrong: refuses("patch Node"),
			limit: switched, says: "a: its Node cannot be changed", reason: "refused: patch Node"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := kubeEdgeNode("a")
			if c.cidr {
				n = clusterNode("a")
			}
			e := newHubEnv(t, append(c.objs, n, kubeEdgeNode("b"), newSwitch("u", edgev1.ModeConvert, named("a", "b")))...)
			if c.from != nil && !e.until("u", time.Second, time.Minute, func() bool { return c.from(e) }) {
				t.Fatalf("does not get there: phase %q", e.phase("a"))
			}
			if c.play != nil {
				c.play(e)
			}
			e.before = c.wrong
			every := max(c.every, 30*time.Second)
			said := false
			if !e.until("u", every, c.limit+3*every, func() bool {
				said = said || strings.Contains(e.complete("u").Message, c.says)
				return failures(e.upgrade("u"))["a"] != ""
			}) {
				t.Fatalf("no end: %+v", e.upgrade("u").Status)
			}
			if got := failures(e.upgrade("u"))["a"]; !strings.Contains(got, c.reason) {
				t.Errorf("reason %q, want %q", got, c.reason)
			}
			if !said {
				t.Errorf("the status did not say %q", c.says)
			}
			// The apiserver, or cloudcore, is well again.
			e.before = nil
			if err := client.IgnoreNotFound(e.direct.Delete(t.Context(), syncNote("a.old-a"))); err != nil {
				t.Fatal(err)
			}
			if !e.until("u", 5*time.Second, 5*time.Minute, func() bool {
				return e.upgrade("u").Status.Renewing == "" && !noNode(e) && e.phase("a") == ""
			}) {
				t.Fatalf("not given back: phase %q, %+v", e.phase("a"), e.upgrade("u").Status)
			}
			if n := e.node("a"); n.Spec.Unschedulable || underMaintenance(n) || n.Labels[edgev1.LabelSwitch] != "" {
				t.Errorf("the node is not as before: %v %+v", n.ObjectMeta, n.Spec)
			}
			if !strings.Contains(failures(e.upgrade("u"))["b"], "a failed") || e.complete("u").Reason != edgev1.ReasonNodesFailed || len(e.upgrade("u").Status.Blocked) > 0 {
				t.Errorf("status %+v", e.upgrade("u").Status)
			}
			if c.then != nil {
				if wrong := c.then(e); wrong != "" {
					t.Error(wrong)
				}
			}
		})
	}
}

func syncNote(name string) *unstructured.Unstructured {
	note := &unstructured.Unstructured{}
	note.SetGroupVersionKind(SyncKind)
	note.SetName(name)
	return note
}

// atWork reports whether node a has its Job, and the hub knows it.
func atWork(e *hubEnv) bool { return readRecord(e.node("a")).Job }

// switches plays the switch of node a, if its Job is at work.
func (e *hubEnv) switches() bool {
	jobs := e.jobs()
	i := slices.IndexFunc(jobs, func(j batchv1.Job) bool { return len(j.Status.Conditions) == 0 })
	if i < 0 {
		return false
	}
	to := newVersions.Kubelet
	if !nodes.IsKubeEdge(e.node("a")) {
		to = kubeEdgeVersion
	}
	e.kubelet("a", to)
	e.jobEnds("a", "")
	return true
}

// returning takes node a, whose pod of a DaemonSet leaves, to where it is to come back.
func returning(e *hubEnv) bool {
	if n := e.node("a"); nodes.HasTaint(n, defaultTaint.taint()) && e.phase("a") == phaseClearing {
		if err := client.IgnoreNotFound(e.direct.Delete(e.t.Context(), daemonPod("agent", "a", false))); err != nil {
			e.t.Fatal(err)
		}
	}
	e.switches()
	return e.phase("a") == phaseReturning
}

// TestHubEndsAnywhere: a conversion with a new Node, and the way back, in which one write fails, or
// succeeds without the hub learning it. Each write in turn; another hub goes on.
func TestHubEndsAnywhere(t *testing.T) {
	// run returns how many writes there were, and the one that failed.
	run := func(t *testing.T, fail int, done bool) (int, string) {
		e := newHubEnv(t, clusterNode("a"), pod("app", "a", "ReplicaSet"), newSwitch("to", edgev1.ModeConvert, named("a")))
		writes, failed := 0, ""
		stop := func(call string) error {
			if strings.HasPrefix(call, "get ") || strings.HasPrefix(call, "list ") {
				return nil
			}
			if writes++; writes == fail {
				failed = call
				return errors.New("the hub ends")
			}
			return nil
		}
		if done {
			e.after = stop
		} else {
			e.before = stop
		}
		for _, name := range []string{"to", "back"} {
			if name == "back" {
				if err := e.direct.Create(t.Context(), newSwitch("back", edgev1.ModeRevert, named("a"))); err != nil {
					t.Fatal(err)
				}
			}
			ended := false
			for range 60 {
				_ = e.pass(name) // the hub may have ended in it
				e.clk.Step(5 * time.Second)
				if e.direct.Get(t.Context(), client.ObjectKey{Name: "a"}, &corev1.Node{}) != nil {
					continue
				}
				if atWork(e) {
					e.switches()
				}
				c := e.complete(name)
				if ended = c != nil && c.Status == metav1.ConditionTrue && e.phase("a") == ""; ended {
					break
				}
			}
			if !ended || e.complete(name).Reason != edgev1.ReasonSucceeded {
				t.Fatalf("%s, after %q failed: phase %q, %+v", name, failed, e.phase("a"), e.upgrade(name).Status)
			}
			n := e.node("a")
			if n.Spec.Unschedulable || underMaintenance(n) || nodes.IsKubeEdge(n) != (name == "back") || n.UID == "old-a" || n.Labels["example.com/kept"] != "yes" {
				t.Fatalf("%s, after %q failed: %v %+v", name, failed, n.ObjectMeta, n.Spec)
			}
		}
		if len(e.jobs()) != 2 {
			t.Fatalf("after %q failed: %d Jobs", failed, len(e.jobs()))
		}
		return writes, failed
	}
	all, _ := run(t, 0, false)
	if all < 20 {
		t.Fatalf("only %d writes", all)
	}
	for i := 1; i <= all; i++ {
		for _, done := range []bool{false, true} {
			t.Run(fmt.Sprintf("write %d, done %v", i, done), func(t *testing.T) {
				t.Parallel()
				_, failed := run(t, i, done)
				t.Log(failed)
			})
		}
	}
}

// TestCloudcoreRace: cloudcore removes its note about the old Node only a while after the deletion, and an
// event still on its way brings it back once. A new Node beside the note would keep edgecore off for good.
func TestCloudcoreRace(t *testing.T) {
	e := newHubEnv(t, clusterNode("a"), newSwitch("u", edgev1.ModeConvert, named("a")), syncNote("a.old-a"))
	var deleted, noted time.Time
	made := false
	e.onDelete = func() error { deleted = time.Now(); return nil }
	e.before = func(call string) error {
		if call != "get Unstructured" || deleted.IsZero() {
			return nil
		}
		since := time.Since(deleted)
		there := since < 600*time.Millisecond || since > 1200*time.Millisecond && since < 1700*time.Millisecond
		if there {
			noted = time.Now()
			return client.IgnoreAlreadyExists(e.direct.Create(t.Context(), syncNote("a.old-a")))
		}
		return client.IgnoreNotFound(e.direct.Delete(t.Context(), syncNote("a.old-a")))
	}
	e.onCreate = func() error {
		made = true
		if quiet := time.Since(noted); quiet < time.Second {
			t.Errorf("a new Node %s after cloudcore's note about the old one", quiet)
		}
		return nil
	}
	if !e.until("u", time.Second, time.Minute, func() bool { return made && e.upgrade("u").Status.Renewing == "" }) {
		t.Fatal("no new Node")
	}
	e.isRenewed("a", "10.200.0.0/26")
}

// TestRenewalStopsNoOtherNode: while one node waits for its new Node, the others go on.
func TestRenewalStopsNoOtherNode(t *testing.T) {
	two := func(s *edgev1.EdgeNodeUpgradeSpec) { s.Nodes, s.Concurrency = []string{"a", "b"}, ptr.To[int32](2) }
	e := newHubEnv(t, clusterNode("a"), kubeEdgeNode("b"), newSwitch("u", edgev1.ModeConvert, two))
	e.before = refuses("create Node")
	if !e.until("u", 5*time.Second, 2*time.Minute, func() bool { return e.phase("b") == phaseSwitching }) {
		t.Fatalf("b waits: %+v", e.upgrade("u").Status)
	}
	if u := e.upgrade("u"); u.Status.Renewing == "" || u.Status.InProgress != 2 {
		t.Errorf("status %+v", u.Status)
	}
}

// alone is a conversion of one node, at work.
func alone(t *testing.T, mode edgev1.UpgradeMode) *hubEnv {
	e := newHubEnv(t, kubeEdgeNode("a"), newSwitch("u", mode, named("a")))
	if !e.until("u", time.Second, time.Minute, func() bool { return atWork(e) }) {
		t.Fatal("no Job")
	}
	return e
}

// TestConflictAtTheEnd: someone else changes the last node just before its end is written.
func TestConflictAtTheEnd(t *testing.T) {
	for _, message := range []string{"", "failed: no route"} {
		e := alone(t, edgev1.ModeConvert)
		if message == "" {
			e.kubelet("a", newVersions.Kubelet)
		}
		e.jobEnds("a", message)
		conflicts := 0
		e.before = func(call string) error {
			if call == "patch Node" && conflicts < 2 {
				conflicts++
				return apierrors.NewConflict(corev1.Resource("nodes"), "a", errors.New("changed"))
			}
			return nil
		}
		for range 10 {
			if err := e.pass("u"); err != nil {
				t.Fatal(err)
			}
			if e.again == 0 {
				break
			}
			if e.phase("a") != "" && message == "" && e.complete("u").Status == metav1.ConditionTrue {
				t.Fatal("complete before the node is given back")
			}
			e.clk.Step(e.again)
		}
		if e.again != 0 || conflicts != 2 || e.phase("a") != "" || e.cordoned("a") || e.complete("u").Status != metav1.ConditionTrue || len(e.upgrade("u").Status.Blocked) > 0 {
			t.Errorf("%q: %d conflicts, phase %q, status %+v", message, conflicts, e.phase("a"), e.upgrade("u").Status)
		}
	}
}

// TestHubAwayWhileBlocked: one error before a long time without a hub fails no node.
func TestHubAwayWhileBlocked(t *testing.T) {
	e := newHubEnv(t, kubeEdgeNode("a"), newSwitch("u", edgev1.ModeConvert, named("a")))
	e.before = refuses("list PodList")
	if err := e.pass("u"); err != nil {
		t.Fatal(err)
	}
	if len(e.upgrade("u").Status.Blocked) != 1 {
		t.Fatal("not said")
	}
	e.before = nil
	e.clk.Step(time.Hour)
	if err := e.pass("u"); err != nil {
		t.Fatal(err)
	}
	if u := e.upgrade("u"); len(failures(u)) > 0 || e.phase("a") != phaseDraining || len(u.Status.Blocked) > 0 {
		t.Errorf("phase %q, status %+v", e.phase("a"), u.Status)
	}
}

// TestNoFailureWhileTheHostSwitches: not even when nodeTimeout is made shorter meanwhile.
func TestNoFailureWhileTheHostSwitches(t *testing.T) {
	e := alone(t, edgev1.ModeConvert)
	e.before = refuses("get Job")
	if err := e.pass("u"); err != nil {
		t.Fatal(err)
	}
	u := e.upgrade("u")
	e.update(u, func() { u.Spec.NodeTimeout = &metav1.Duration{Duration: 10 * time.Minute} })
	if e.until("u", time.Minute, 18*time.Minute, func() bool { return len(failures(e.upgrade("u"))) > 0 }) {
		t.Fatalf("failed before the host's deadline: %v", failures(e.upgrade("u")))
	}
	if !e.until("u", time.Minute, 5*time.Minute, func() bool { return len(failures(e.upgrade("u"))) > 0 }) {
		t.Fatal("no end")
	}
}

// TestGoodNodeThatCannotBeWritten: it is not taken back when only its end was refused.
func TestGoodNodeThatCannotBeWritten(t *testing.T) {
	good := func(t *testing.T, e *hubEnv) *corev1.Node {
		t.Helper()
		if e.complete("u").Status == metav1.ConditionTrue {
			t.Fatal("complete with a cordoned node")
		}
		e.before = refuses("patch Node")
		if !e.until("u", time.Minute, 45*time.Minute, func() bool { return failures(e.upgrade("u"))["a"] != "" }) {
			t.Fatalf("no end: %+v", e.upgrade("u").Status)
		}
		e.before = nil
		e.until("u", time.Minute, 2*time.Minute, func() bool { return e.phase("a") == "" })
		n := e.node("a")
		if n.Spec.Unschedulable || n.Labels[edgev1.LabelBuild] != "2027.01" || e.phase("a") != "" {
			t.Errorf("%v %+v", n.ObjectMeta, n.Spec)
		}
		return n
	}
	t.Run("convert", func(t *testing.T) {
		e := alone(t, edgev1.ModeConvert)
		e.switches()
		if n := good(t, e); strings.HasSuffix(n.Labels[edgev1.LabelConversion], "-switching") {
			t.Error("it may still change sides")
		}
	})
	t.Run("upgrade", func(t *testing.T) {
		e := newHubEnv(t, edgeNode("a"), newUpgrade("u", nil))
		if !e.until("u", time.Second, time.Minute, func() bool { return e.phase("a") == phaseUpgrading }) {
			t.Fatal("not started")
		}
		e.agent("a")
		if v, _ := nodes.Decode[edgev1.Target](good(t, e), edgev1.AnnotationTargetVersion); v.Versions != newVersions {
			t.Errorf("target %+v", v)
		}
	})
}

// TestTurnForANewNode: a node does not fail because another one's new Node takes long.
func TestTurnForANewNode(t *testing.T) {
	e := newHubEnv(t, clusterNode("a"), clusterNode("b"), newSwitch("u", edgev1.ModeConvert, func(s *edgev1.EdgeNodeUpgradeSpec) {
		s.Nodes, s.Concurrency = []string{"a", "b"}, ptr.To[int32](2)
	}))
	e.before = refuses("create Node")
	if e.until("u", time.Minute, 15*time.Minute, func() bool { return len(failures(e.upgrade("u"))) > 0 }) {
		t.Fatalf("%v", failures(e.upgrade("u")))
	}
	e.before = refuses("get ConfigMap") // for one pass
	if err := e.pass("u"); err != nil {
		t.Fatal(err)
	}
	e.before = nil
	if !e.until("u", 5*time.Second, time.Minute, func() bool { return e.upgrade("u").Status.Renewing == "" && e.phase("b") == phaseSwitching }) {
		t.Errorf("b: phase %q, %+v", e.phase("b"), e.upgrade("u").Status)
	}
}

// TestRenewalOfANodeThatChanges: the kubelet writes its status now and then, which must not put the limit off.
func TestRenewalOfANodeThatChanges(t *testing.T) {
	e := newHubEnv(t, clusterNode("a"), newSwitch("u", edgev1.ModeConvert, named("a")))
	e.before = refuses("delete Node")
	i := 0
	if !e.until("u", time.Minute, 30*time.Minute, func() bool {
		n := e.node("a")
		i++
		e.update(n, func() { nodes.SetAnnotation(n, "example.com/beat", strings.Repeat("x", i)) })
		return failures(e.upgrade("u"))["a"] != ""
	}) {
		t.Fatalf("no end: %+v", e.upgrade("u").Status)
	}
	if !e.until("u", 5*time.Second, time.Minute, func() bool { return e.phase("a") == "" && e.upgrade("u").Status.Renewing == "" }) || e.cordoned("a") {
		t.Errorf("phase %q, %+v", e.phase("a"), e.upgrade("u").Status)
	}
}

// TestDrainTimeoutIsTheLimitOfEvictions: a refusal of another kind than a budget's does not end the drain sooner.
func TestDrainTimeoutIsTheLimitOfEvictions(t *testing.T) {
	e := newEnv(t, edgeNode("a"), pod("app", "a", "ReplicaSet"), newUpgrade("u", func(s *edgev1.EdgeNodeUpgradeSpec) {
		s.DrainTimeout = &metav1.Duration{Duration: time.Hour}
	}))
	e.r.Client = interceptor.NewClient(e.c.(client.WithWatch), interceptor.Funcs{
		SubResourceCreate: func(context.Context, client.Client, string, client.Object, client.Object, ...client.SubResourceCreateOption) error {
			return errors.New("a webhook")
		}})
	for range 58 {
		e.reconcile("u")
		e.clk.Step(time.Minute)
	}
	if m := e.complete("u").Message; e.phase("a") != phaseDraining || !strings.Contains(m, "a webhook") {
		t.Fatalf("phase %q, %s", e.phase("a"), m)
	}
	e.clk.Step(5 * time.Minute)
	e.reconcile("u")
	if f := failures(e.upgrade("u"))["a"]; !strings.Contains(f, "default/app: eviction") || !strings.Contains(f, "a webhook") {
		t.Errorf("%q", f)
	}
}
