package upgrade

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/convert"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/controller/podcidr"
)

const clusterCIDR = "10.244.1.0/24"

// renewEnv has KubeEdge nodes with podCIDRs of the cluster, and a range of 2k8s-hub's own.
type renewEnv struct {
	*env
	onCreate, onDelete func() error // before that is done to a Node
}

func newRenewEnv(t *testing.T, objs ...client.Object) *renewEnv {
	nothing := func() error { return nil }
	e := &renewEnv{newSwitchEnv(t, objs...), nothing, nothing}
	e.c = interceptor.NewClient(e.c.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			if _, ok := o.(*corev1.Node); ok {
				if err := e.onCreate(); err != nil {
					return err
				}
				o.SetUID(uuid.NewUUID())
			}
			return c.Create(ctx, o, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.DeleteOption) error {
			if _, ok := o.(*corev1.Node); ok {
				if err := e.onDelete(); err != nil {
					return err
				}
			}
			return c.Delete(ctx, o, opts...)
		},
	})
	e.hub()
	return e
}

// hub starts another hub, which remembers nothing.
func (e *renewEnv) hub() {
	e.r.Client, e.r.Pods = e.c, e.c
	e.r.Convert = &convert.Jobs{Client: e.c, Reader: e.c}
	e.r.PodCIDRs = &podcidr.Allocator{Client: e.c, DefaultRange: netip.MustParsePrefix("10.200.0.0/24"), Reserved: e.r.PodCIDRs.Reserved}
}

// stepsUntil reconciles until done, which an error may come with.
func (e *renewEnv) stepsUntil(done *bool) {
	e.t.Helper()
	for range 20 {
		_, err := e.r.Reconcile(e.t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "u"}})
		if *done {
			return
		}
		if err != nil {
			e.t.Fatal(err)
		}
	}
	e.t.Fatal("not done")
}

func clusterNode(name string) *corev1.Node {
	n := kubeEdgeNode(name, "example.com/kept", "yes")
	n.UID = types.UID("old-" + name)
	n.Status.Capacity = corev1.ResourceList{corev1.ResourcePods: resource.MustParse("110")}
	n.Annotations = map[string]string{"example.com/note": "kept"}
	n.Spec.PodCIDR, n.Spec.PodCIDRs = clusterCIDR, []string{clusterCIDR}
	n.Spec.Taints = []corev1.Taint{{Key: "example.com/taint", Effect: corev1.TaintEffectNoSchedule}}
	return n
}

// isRenewed checks that a node has a Node of its own kind with another podCIDR.
func (e *renewEnv) isRenewed(name, cidr string) {
	e.t.Helper()
	n, old := e.node(name), clusterNode(name)
	if n.UID == old.UID || n.Spec.PodCIDR != cidr || len(n.Spec.PodCIDRs) != 1 || n.Spec.PodCIDRs[0] != cidr {
		e.t.Fatalf("UID %q, podCIDR %s %v", n.UID, n.Spec.PodCIDR, n.Spec.PodCIDRs)
	}
	if n.Labels["example.com/kept"] != "yes" || n.Annotations["example.com/note"] != "kept" || !nodes.HasTaint(n, &old.Spec.Taints[0]) ||
		!nodes.IsKubeEdge(n) || !nodes.IsReady(n) {
		e.t.Fatalf("not the node of before: %+v", n)
	}
	if !n.Spec.Unschedulable || !nodes.HasTaint(n, defaultTaint.taint()) || !nodes.IsConversion(n) || e.phase(name) != phaseSwitching {
		e.t.Fatalf("not ready to be switched: %+v %+v", n.ObjectMeta, n.Spec)
	}
	if u := e.upgrade("u"); u.Status.Renewing != "" || len(failures(u)) > 0 {
		e.t.Fatalf("status %+v", u.Status)
	}
}

func TestNewPodCIDR(t *testing.T) {
	two := func(s *edgev1.EdgeNodeUpgradeSpec) { s.Nodes, s.Concurrency = []string{"a", "b"}, ptr.To[int32](2) }
	e := newRenewEnv(t, clusterNode("a"), clusterNode("b"), newSwitch("u", edgev1.ModeConvert, two))
	e.steps("u", 12)
	e.isRenewed("a", "10.200.0.0/26")
	e.isRenewed("b", "10.200.0.64/26")
	if len(e.jobs()) != 2 {
		t.Fatalf("%d jobs", len(e.jobs()))
	}
	if ev := e.events(); !strings.Contains(ev, "podCIDR 10.200.0.0/26 instead of "+clusterCIDR) {
		t.Errorf("events:\n%s", ev)
	}
	uid := e.node("a").UID
	for _, n := range []string{"a", "b"} {
		e.kubelet(n, newVersions.Kubelet)
		e.jobEnds(n, "")
	}
	e.steps("u", 6)
	if c := e.complete("u"); c.Reason != edgev1.ReasonSucceeded {
		t.Fatalf("%+v", c)
	}
	// Neither the way back nor another conversion needs another Node.
	if err := e.c.Create(t.Context(), newSwitch("back", edgev1.ModeRevert, named("a"))); err != nil {
		t.Fatal(err)
	}
	e.steps("back", 6)
	e.kubelet("a", kubeEdgeVersion)
	e.jobEnds("a", "")
	e.steps("back", 6)
	if err := e.c.Create(t.Context(), newSwitch("again", edgev1.ModeConvert, named("a"))); err != nil {
		t.Fatal(err)
	}
	e.steps("again", 6)
	if n := e.node("a"); n.UID != uid || e.phase("a") != phaseSwitching {
		t.Fatalf("UID %s, not %s; phase %q", n.UID, uid, e.phase("a"))
	}
}

func TestNewPodCIDRRefused(t *testing.T) {
	kept := clusterNode("a")
	kept.Finalizers = []string{"example.com/x"}
	unset := newRenewEnv(t, clusterNode("a"), newSwitch("u", edgev1.ModeConvert, named("a")))
	cm := settings()
	unset.update(cm, func() { delete(cm.Data, "renew-pod-cidrs") })
	for want, e := range map[string]*renewEnv{
		"see renew-pod-cidrs": unset,
		"example.com/x":       newRenewEnv(t, kept, newSwitch("u", edgev1.ModeConvert, named("a"))),
	} {
		e.steps("u", 3)
		if got := failures(e.upgrade("u"))["a"]; !strings.Contains(got, want) || !strings.Contains(got, clusterCIDR) || e.cordoned("a") {
			t.Errorf("%q, want %q", got, want)
		}
	}
	e := newRenewEnv(t, clusterNode("a"), newSwitch("u", edgev1.ModeConvert, named("a")))
	e.r.PodCIDRs.Reserved = func(context.Context) ([]netip.Prefix, error) { return []netip.Prefix{e.r.PodCIDRs.DefaultRange}, nil }
	e.steps("u", 8)
	if n := e.node("a"); !strings.Contains(failures(e.upgrade("u"))["a"], "no free /26") || n.UID != clusterNode("a").UID || n.Spec.Unschedulable || underMaintenance(n) {
		t.Errorf("a full range: %v, %+v", failures(e.upgrade("u")), n.Spec)
	}
}

// TestStoppedHalfWay: the hub ends after it has deleted the Node, and another one goes on.
func TestStoppedHalfWay(t *testing.T) {
	for name, meanwhile := range map[string]func(*renewEnv){
		"no Node": func(*renewEnv) {},
		"edgecore has made one": func(e *renewEnv) {
			n := kubeEdgeNode("a")
			n.Spec.PodCIDR = "10.244.7.0/24"
			if err := e.c.Create(t.Context(), n); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newRenewEnv(t, clusterNode("a"), newSwitch("u", edgev1.ModeConvert, named("a")))
			stopped := false
			e.onCreate = func() error { stopped = true; return errors.New("stopped") }
			e.stepsUntil(&stopped)
			if err := e.c.Get(t.Context(), client.ObjectKey{Name: "a"}, &corev1.Node{}); err == nil {
				t.Fatal("the Node is there")
			}
			e.onCreate = e.onDelete
			meanwhile(e)
			e.hub()
			e.steps("u", 3)
			e.isRenewed("a", "10.200.0.0/26")
		})
	}
}

// TestKubeEdgeForgets: a new Node before cloudcore has forgotten the old one would keep edgecore off.
func TestKubeEdgeForgets(t *testing.T) {
	note := &unstructured.Unstructured{}
	note.SetGroupVersionKind(SyncKind)
	note.SetName("a.old-a")
	e := newRenewEnv(t, clusterNode("a"), newSwitch("u", edgev1.ModeConvert, named("a")), note)
	deleted := false
	e.onDelete = func() error { deleted = true; return nil }
	e.stepsUntil(&deleted)
	if err := e.c.Get(t.Context(), client.ObjectKey{Name: "a"}, &corev1.Node{}); err == nil {
		t.Fatal("the new Node is there before the old one is forgotten")
	}
	if m := e.complete("u").Message; !strings.Contains(m, "a: its old Node is deleted") || !strings.Contains(m, "ClusterObjectSync") {
		t.Errorf("message %q", m)
	}
	if err := e.c.Delete(t.Context(), note); err != nil {
		t.Fatal(err)
	}
	e.steps("u", 4)
	e.isRenewed("a", "10.200.0.0/26")
	if m := e.complete("u").Message; !strings.Contains(m, "a: its Job has no pod yet") {
		t.Errorf("message %q", m)
	}
}

// TestNodeChangedMeanwhile: a change of someone else just before the deletion is not lost.
func TestNodeChangedMeanwhile(t *testing.T) {
	e := newRenewEnv(t, clusterNode("a"), newSwitch("u", edgev1.ModeConvert, named("a")))
	changed := false
	e.onDelete = func() error {
		if !changed {
			changed = true
			n := e.node("a")
			e.update(n, func() { n.Labels["example.com/new"] = "yes" })
		}
		return nil
	}
	e.stepsUntil(&changed)
	e.steps("u", 6)
	e.isRenewed("a", "10.200.0.0/26")
	if e.node("a").Labels["example.com/new"] != "yes" {
		t.Error("the change is lost")
	}
}
