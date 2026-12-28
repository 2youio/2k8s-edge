package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
)

func TestLocalWritesCondition(t *testing.T) {
	var many []cache.SetAside
	for i := range uint64(9) {
		many = append(many, cache.SetAside{ID: 100 + i, Resource: "widgets.example.com", Name: "w", Why: "it is gone on the core", IfLost: "restart it"})
	}
	waits := []cache.Undelivered{{Resource: "widgets.example.com", Namespace: "ns", Name: "w2", Why: strings.Repeat("no", 1000), Since: time.Unix(0, 0)}}
	for name, tc := range map[string]struct {
		aside   []cache.SetAside
		waiting []cache.Undelivered
		reason  string
		has     []string
	}{
		"nothing": {nil, nil, edgev1.ReasonDelivered, nil},
		"aside":   {many[:1], waits, edgev1.ReasonSetAside, []string{"widgets.example.com w was not delivered: it is gone on the core: restart it", "annotate --overwrite node n1 edge.2you.io/local-writes-cleared=100", "ns/w2 waits since 1970"}},
		"many":    {many, nil, edgev1.ReasonSetAside, []string{"9 in all", "cleared=108"}},
		"lost":    {append(many[:8:8], cache.SetAside{ID: 200, Why: "lost"}), nil, edgev1.ReasonRecordsLost, []string{"lost: writes are refused", "cleared=200"}},
		"waiting": {nil, waits, edgev1.ReasonWaitsForWrite, []string{"ns/w2 waits"}},
	} {
		c := conditionOf(tc.aside, tc.waiting, "n1")
		if c.Reason != tc.reason || (c.Status == corev1.ConditionTrue) != (tc.has == nil) || len(c.Message) > 2000 {
			t.Errorf("%s: %+v", name, c)
		}
		for _, h := range tc.has {
			if !strings.Contains(c.Message, h) {
				t.Errorf("%s: no %q in %s", name, h, c.Message)
			}
		}
	}
}

type fakeLocalWrites struct {
	aside []cache.SetAside
	node  *corev1.Node
	reads int
}

func (f *fakeLocalWrites) Stored(cache.Identity, schema.GroupVersionResource, string, string) (runtime.Object, error) {
	f.reads++
	return f.node, nil
}

func (f *fakeLocalWrites) LocalWrites(time.Time) ([]cache.SetAside, []cache.Undelivered) {
	return f.aside, nil
}

func (f *fakeLocalWrites) ClearLocalWrites(upTo uint64) error {
	f.aside = slices.DeleteFunc(f.aside, func(a cache.SetAside) bool { return a.ID <= upTo })
	return nil
}

func TestLocalWritesReport(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}
	client := fake.NewClientset(node)
	c := &fakeLocalWrites{node: node}
	r := localWritesReport{cache: c, client: client, node: "n1"}
	// once returns the condition's reason after a report.
	once := func() string {
		t.Helper()
		if err := r.once(t.Context()); err != nil {
			t.Fatal(err)
		}
		n, err := client.CoreV1().Nodes().Get(t.Context(), "n1", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		c.node = n
		if cond := nodes.Condition(n, edgev1.ConditionEdgeLocalWritesDelivered); cond != nil {
			return cond.Reason
		}
		return ""
	}
	if got := once() + once(); got != "" || c.reads != 1 {
		t.Errorf("nothing to report: %q after %d reads", got, c.reads)
	}
	c.aside = []cache.SetAside{{ID: 7, Resource: "widgets.example.com", Name: "w", Why: "gone"}}
	if got := once(); got != edgev1.ReasonSetAside {
		t.Errorf("set aside: %q", got)
	}
	n := c.node.DeepCopy()
	n.Annotations = map[string]string{edgev1.AnnotationLocalWritesCleared: "7"}
	if _, err := client.CoreV1().Nodes().Update(t.Context(), n, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	c.node = n
	if got := once(); got != edgev1.ReasonDelivered || len(c.aside) != 0 {
		t.Errorf("cleared: %q, %v", got, c.aside)
	}
	once()
	reads := c.reads
	if once(); c.reads != reads {
		t.Error("it goes on reading the Node")
	}
}
