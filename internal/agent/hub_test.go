package agent

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/upgrade"
)

type allTunnels struct{}

func (allTunnels) HasTunnel(string) bool { return true }

// TestHubAndAgent runs the upgrade controller and the agent against one API.
func TestHubAndAgent(t *testing.T) {
	for _, good := range []bool{true, false} {
		h := newHost(t, nil)
		s := runtime.NewScheme()
		_ = clientgoscheme.AddToScheme(s)
		_ = edgev1.AddToScheme(s)
		n := h.node()
		n.ResourceVersion = ""
		n.Labels = map[string]string{edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge, edgev1.LabelBuild: "2026.12"}
		u := &edgev1.EdgeNodeUpgrade{ObjectMeta: metav1.ObjectMeta{Name: "u", UID: "u"},
			Spec: edgev1.EdgeNodeUpgradeSpec{Build: newTarget.Build, Versions: newVersions}}
		h.c = fake.NewClientBuilder().WithScheme(s).WithObjects(n, u).WithStatusSubresource(u).
			WithIndex(&corev1.Pod{}, upgrade.PodNodeNameIndex, upgrade.PodNodeName).Build()
		h.bad[newVersions.KubeAPI] = !good
		hub := &upgrade.Reconciler{Client: h.c, Clock: h.clk, Tunnels: allTunnels{},
			Evictor: upgrade.ClientEvictor{Client: h.c}, Recorder: record.NewFakeRecorder(100)}
		h.pass()
		for range 4 {
			if _, err := hub.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(u)}); err != nil {
				t.Fatal(err)
			}
			h.pass()
		}
		if err := h.c.Get(t.Context(), client.ObjectKeyFromObject(u), u); err != nil {
			t.Fatal(err)
		}
		reason := meta.FindStatusCondition(u.Status.Conditions, edgev1.UpgradeComplete).Reason
		n = h.node()
		if n.Spec.Unschedulable {
			t.Error("left cordoned")
		}
		if good {
			h.want(newVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
			if reason != edgev1.ReasonSucceeded || n.Labels[edgev1.LabelBuild] != "2027.01" {
				t.Errorf("%s, labels %v", reason, n.Labels)
			}
			continue
		}
		h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonRolledBack, "")
		if reason != edgev1.ReasonNodesFailed || n.Labels[edgev1.LabelBuild] != "2026.12" ||
			!strings.Contains(u.Status.Failed[0].Reason, "RolledBack: 2k8s-kube-api 0.9.0: not healthy within 5m0s") {
			t.Errorf("%s, failed %+v, labels %v", reason, u.Status.Failed, n.Labels)
		}
	}
}
