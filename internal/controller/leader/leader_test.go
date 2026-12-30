package leader

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/apitest"
	"github.com/2youio/2k8s-edge/internal/controller/controllertest"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

func edgeNode(name, site string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{
		edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge, edgev1.LabelSite: site}}}
}

var defaultRange = netip.MustParsePrefix("10.64.0.0/16")

// start runs the controllers of a hub until the test or the returned func ends them.
func start(t *testing.T, api *apitest.Server, cfg Config) (stop func()) {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	api.Users["t"] = authnv1.UserInfo{Username: "hub"}
	cfg.REST = &rest.Config{Host: srv.URL, BearerToken: "t", QPS: 100, Burst: 100}
	cfg.Namespace = "2k8s-edge"
	cfg.Tunnels = controllertest.Down{}
	cfg.LeaseDuration = 1500 * time.Millisecond
	cfg.MinBackoff, cfg.MaxBackoff, cfg.KubeEdgePeriod = 10*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond
	cfg.Logger = slog.New(slog.DiscardHandler)
	return tunneltest.Run(t, func(ctx context.Context) error {
		Run(ctx, cfg)
		return nil
	})
}

func holder(api *apitest.Server) string { return api.LeaseHolder("2k8s-edge", LeaseName) }

func podCIDR(api *apitest.Server, node string) string {
	var n corev1.Node
	api.Get(apitest.Nodes, "", node, &n)
	return n.Spec.PodCIDR
}

func TestControllersRun(t *testing.T) {
	api := apitest.New()
	n := edgeNode("edge-1", "berlin")
	n.Status.Images = []corev1.ContainerImage{{Names: []string{"a"}}}
	api.Put(n)
	api.Put(&edgev1.Site{ObjectMeta: metav1.ObjectMeta{Name: "berlin"},
		Spec: edgev1.SiteSpec{PodCIDR: "10.65.0.0/24", AutonomySeconds: ptr.To[int64](60)}})
	stop := start(t, api, Config{DefaultRange: defaultRange})
	tunneltest.Eventually(t, func() bool {
		var s edgev1.Site
		return api.Get(edgev1.SchemeGroupVersion.WithResource("sites"), "", "berlin", &s) && s.Status.ConnectedTunnels == 1 && len(s.Status.PodCIDRAllocations) == 1
	})
	tunneltest.Eventually(t, func() bool {
		var got corev1.Node
		api.Get(apitest.Nodes, "", "edge-1", &got)
		return got.Spec.PodCIDR == "10.65.0.0/26" && got.Annotations[edgev1.AnnotationAutonomySeconds] == "60" &&
			len(got.Status.Images) == 1 // dropped in the cache only
	})
	stop()
	if h := holder(api); h != "" {
		t.Fatalf("lease still held by %q", h)
	}
}

func TestRunsWithoutPodCIDRs(t *testing.T) {
	api := apitest.New()
	n := edgeNode("edge-1", "berlin")
	n.Spec.Taints = []corev1.Taint{{Key: edgev1.TaintPodCIDRPending, Effect: corev1.TaintEffectNoSchedule}}
	api.Put(n)
	api.Put(&edgev1.Site{ObjectMeta: metav1.ObjectMeta{Name: "berlin"}, Spec: edgev1.SiteSpec{PodCIDR: "10.65.0.0/24"}})
	start(t, api, Config{NoPodCIDRs: true})
	var s edgev1.Site
	tunneltest.Eventually(t, func() bool {
		var got corev1.Node
		api.Get(apitest.Nodes, "", "edge-1", &got)
		return len(got.Spec.Taints) == 0 && api.Get(edgev1.SchemeGroupVersion.WithResource("sites"), "", "berlin", &s) && s.Status.ConnectedTunnels == 1
	})
	if cidr := podCIDR(api, "edge-1"); cidr != "" || len(s.Status.PodCIDRAllocations) != 0 || len(s.Status.Conditions) != 1 || s.Status.Conditions[0].Type != edgev1.SiteReady {
		t.Fatalf("podCIDR %q, status %+v", cidr, s.Status)
	}
}

// TestWithoutRightsForZones: a hub with an older manifest does all else.
func TestWithoutRightsForZones(t *testing.T) {
	api := apitest.New()
	var asked atomic.Bool
	api.Authorize = func(r apitest.Request) bool {
		if r.Resource == "endpointslices" {
			asked.Store(true)
			return false
		}
		return true
	}
	api.Put(edgeNode("edge-1", ""))
	start(t, api, Config{DefaultRange: defaultRange})
	tunneltest.Eventually(t, asked.Load)
	api.Put(edgeNode("edge-2", ""))
	tunneltest.Eventually(t, func() bool { return podCIDR(api, "edge-2") != "" })
}

func TestStartsOnceCRDsAppear(t *testing.T) {
	api := apitest.New()
	api.Serve(edgev1.GroupName, false)
	api.Put(edgeNode("edge-1", ""))
	start(t, api, Config{DefaultRange: defaultRange})
	time.Sleep(300 * time.Millisecond)
	for _, r := range api.Requests() {
		if r.Resource == "nodes" || r.Resource == "leases" {
			t.Fatalf("%s without the CRDs", r)
		}
	}
	api.Serve(edgev1.GroupName, true)
	tunneltest.Eventually(t, func() bool { return podCIDR(api, "edge-1") != "" })
}

// TestKubeEdgeComesAndGoes: its CRDs and the right to read them start and end what belongs to it.
func TestKubeEdgeComesAndGoes(t *testing.T) {
	api := apitest.New()
	n := edgeNode("edge-1", "")
	delete(n.Labels, edgev1.LabelEdgeAgent)
	n.Labels[edgev1.LabelEdgeRole] = ""
	n.Labels[edgev1.LabelSite] = "berlin"
	n.Status.NodeInfo.KubeletVersion = "v1.33.0-kubeedge-v1.20.0"
	api.Put(n)
	var granted atomic.Bool
	api.Authorize = func(r apitest.Request) bool { return r.Group != apitest.KubeEdge || granted.Load() }
	start(t, api, Config{DefaultRange: defaultRange})
	zone := func() string {
		var n corev1.Node
		api.Get(apitest.Nodes, "", "edge-1", &n)
		return n.Labels[corev1.LabelTopologyZone]
	}
	tunneltest.Eventually(t, func() bool { return holder(api) != "" })
	time.Sleep(300 * time.Millisecond)
	for _, r := range api.Requests() {
		if r.Group == apitest.KubeEdge {
			t.Fatalf("%s without KubeEdge", r)
		}
	}
	api.Serve(apitest.KubeEdge, true)
	time.Sleep(300 * time.Millisecond)
	for _, r := range api.Requests() {
		if r.Verb == "watch" && r.Group == apitest.KubeEdge {
			t.Fatalf("%s without the rights", r)
		}
	}
	granted.Store(true)
	tunneltest.Eventually(t, func() bool { return zone() == "berlin" })
	api.Serve(apitest.KubeEdge, false)
	time.Sleep(300 * time.Millisecond)
	apitest.Edit(api, apitest.Nodes, "", "edge-1", func(n *corev1.Node) { delete(n.Labels, corev1.LabelTopologyZone) })
	time.Sleep(300 * time.Millisecond)
	if zone() != "" {
		t.Error("goes on without KubeEdge")
	}
}

func TestLeadsAgainAfterLosingTheLease(t *testing.T) {
	api := apitest.New()
	api.Put(edgeNode("edge-1", ""))
	start(t, api, Config{DefaultRange: defaultRange})
	tunneltest.Eventually(t, func() bool { return podCIDR(api, "edge-1") != "" })
	first := holder(api)

	// Another hub took the Lease, and dies.
	api.TakeLease("2k8s-edge", LeaseName)
	tunneltest.Eventually(t, func() bool { h := holder(api); return h != "other" && h != "" })
	if again := holder(api); again == first {
		t.Fatalf("%q never stopped", first)
	}
	api.Put(edgeNode("edge-2", ""))
	tunneltest.Eventually(t, func() bool { return podCIDR(api, "edge-2") != "" })
	if a, b := podCIDR(api, "edge-1"), podCIDR(api, "edge-2"); a == b || !strings.HasPrefix(b, "10.64.0.") {
		t.Fatalf("podCIDRs %s and %s", a, b)
	}
}

func TestSettles(t *testing.T) {
	api := apitest.New()
	stop := start(t, api, Config{DefaultRange: defaultRange, Settle: time.Hour})
	time.Sleep(100 * time.Millisecond)
	if r := api.Requests(); len(r) > 0 {
		t.Fatalf("started at once: %v", r)
	}
	stop()
}
