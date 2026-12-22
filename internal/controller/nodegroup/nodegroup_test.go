package nodegroup

import (
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

type env struct {
	t   *testing.T
	c   client.Client
	rec *events.FakeRecorder
	r   *Reconciler
}

func newEnv(t *testing.T, objs ...client.Object) *env {
	s := nodes.Scheme()
	s.AddKnownTypeWithName(kind, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(kind.GroupVersion().WithKind("NodeGroupList"), &unstructured.UnstructuredList{})
	e := &env{t: t, rec: events.NewFakeRecorder(100)}
	e.c = fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
	e.r = &Reconciler{Client: e.c, Groups: e.c, Recorder: e.rec}
	return e
}

// node has the labels site, zone and belonging-to of a word "site/zone/group", and the
// annotation of what they last were.
func node(name, labels, last string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{edgev1.LabelEdgeRole: ""}}}
	n.Status.NodeInfo.KubeletVersion = "v1.33.0-kubeedge-v1.20.0"
	for i, v := range strings.Split(labels, "/") {
		nodes.SetLabel(n, []string{edgev1.LabelSite, corev1.LabelTopologyZone, labelBelongingTo}[i], v)
	}
	nodes.SetAnnotation(n, edgev1.AnnotationNodeGroup, last)
	return n
}

func nodeGroup(name string, spec map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetGroupVersionKind(kind)
	u.SetName(name)
	return u
}

func with(names ...any) map[string]any {
	return map[string]any{"nodes": names, "topologyEnabled": true, "other": "kept"}
}

func (e *env) reconcile() {
	e.t.Helper()
	if _, err := e.r.Reconcile(e.t.Context(), ctrl.Request{}); err != nil {
		e.t.Fatal(err)
	}
}

// state is "<site>/<zone>/<annotation>" of a node, and the groups that list it.
func (e *env) state(name string) string {
	e.t.Helper()
	var n corev1.Node
	if err := e.c.Get(e.t.Context(), client.ObjectKey{Name: name}, &n); err != nil {
		e.t.Fatal(err)
	}
	groups, err := e.r.read(e.t.Context())
	if err != nil {
		e.t.Fatal(err)
	}
	return fmt.Sprintf("%s/%s/%s in %v", n.Labels[edgev1.LabelSite], n.Labels[corev1.LabelTopologyZone], n.Annotations[edgev1.AnnotationNodeGroup], sets.List(groups.of[name]))
}

func TestSync(t *testing.T) {
	a, b := nodeGroup("a", with("n")), nodeGroup("b", with())
	for _, c := range []struct {
		name   string
		node   *corev1.Node
		groups []client.Object
		want   string
	}{
		{"a member without a site", node("n", "/a/a", ""), []client.Object{a}, "a/a/a in [a]"},
		{"a member without any label", node("n", "", ""), []client.Object{a}, "a/a/a in [a]"},
		{"a member by labels", node("n", "", ""), []client.Object{nodeGroup("m", map[string]any{"matchLabels": map[string]any{edgev1.LabelEdgeRole: ""}})}, "m/m/m in []"},
		{"a site without a group", node("n", "c", ""), nil, "c/c/c in [c]"},
		{"a site with a group", node("n", "b", ""), []client.Object{b}, "b/b/b in [b]"},
		{"never the same: the site wins", node("n", "b/a/a", ""), []client.Object{a, b}, "b/b/b in [b]"},
		{"the site has changed", node("n", "b/a/a", "a"), []client.Object{a, b}, "b/b/b in [b]"},
		{"the site was removed", node("n", "/a/a", "a"), []client.Object{a}, "// in []"},
		{"the group has changed", node("n", "b/b/a", "b"), []client.Object{a, b}, "a/a/a in [a]"},
		{"taken out of its group", node("n", "b/b/b", "b"), []client.Object{b}, "// in []"},
		{"its group was deleted", node("n", "b/b/b", "b"), nil, "b/b/b in [b]"},
		{"the zone was removed", node("n", "a//a", "a"), []client.Object{a}, "a/a/a in [a]"},
		{"a zone of its own", node("n", "/rack-1", ""), nil, "/rack-1/ in []"},
		{"in two groups", node("n", "/b/b", ""), []client.Object{a, nodeGroup("b", with("n"))}, "b/b/b in [a b]"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, append([]client.Object{c.node.DeepCopy()}, c.groups...)...)
			for range 2 {
				e.reconcile()
				if got := e.state("n"); got != c.want {
					t.Fatalf("%s, want %s", got, c.want)
				}
			}
		})
	}
}

func TestBothKindsShareAGroup(t *testing.T) {
	converted := node("new", "a", "")
	converted.Labels[edgev1.LabelEdgeAgent] = edgev1.EdgeAgent2k8sEdge
	converted.Status.NodeInfo.KubeletVersion = "v1.34.2"
	core := node("core", "a", "")
	delete(core.Labels, edgev1.LabelEdgeRole)
	core.Status.NodeInfo.KubeletVersion = "v1.34.2"
	e := newEnv(t, node("old", "a/a/a", "a"), converted, core, nodeGroup("a", map[string]any{"nodes": []any{"old", "gone"}, "other": "kept"}))
	e.reconcile()
	if got := e.state("new"); got != "a/a/a in [a]" {
		t.Errorf("a 2k8s-edge node: %s", got)
	}
	if got := e.state("core"); got != "a// in []" {
		t.Errorf("a core node: %s", got)
	}
	groups, _ := e.r.read(t.Context())
	spec := groups.byName["a"].from.Object["spec"].(map[string]any)
	if spec["topologyEnabled"] != true || spec["other"] != "kept" {
		t.Errorf("spec %v", spec)
	}
}

func TestStuckInAGroup(t *testing.T) {
	e := newEnv(t, node("n", "b/b/a", "a"), nodeGroup("a", map[string]any{"matchLabels": map[string]any{edgev1.LabelEdgeRole: ""}}))
	e.reconcile()
	if got := e.state("n"); got != "b/b/a in []" {
		t.Error(got)
	}
	if len(e.rec.Events) != 1 {
		t.Error("no event")
	}
}

// TestWithoutKubeEdgeNodes: KubeEdge is on its way out, and its groups must not come back.
func TestWithoutKubeEdgeNodes(t *testing.T) {
	n := node("n", "a/a/a", "a")
	n.Status.NodeInfo.KubeletVersion = "v1.34.2"
	e := newEnv(t, n)
	e.reconcile()
	if got := e.state("n"); got != "a/a/a in []" {
		t.Error(got)
	}
}

func TestSettled(t *testing.T) {
	for labels, want := range map[string]bool{"": true, "a/a/a": true, "a/a/": true, "a//a": false, "/a/a": false, "a/a/b": false, "/x/": true} {
		if got := Settled(node("n", labels+strings.Repeat("/", 2-strings.Count(labels, "/")), "")); got != want {
			t.Errorf("%q: %t", labels, got)
		}
	}
}
