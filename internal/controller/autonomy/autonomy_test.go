package autonomy

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/apitest"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

// forever is what tolerates returns without a limit.
const forever = -1

var pods = corev1.SchemeGroupVersion.WithResource("pods")

type env struct {
	t   *testing.T
	api *apitest.Server
}

// start runs the controller with what is at the apiserver, which first refuses some watches of
// pods as too old: as the answer or, every other one, as an event.
func start(t *testing.T, api *apitest.Server, tooOld int32) *env {
	t.Helper()
	e := &env{t: t, api: api}
	var expired atomic.Int32
	expired.Store(tooOld)
	api.Users["t"] = authnv1.UserInfo{Username: "hub"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/pods" && r.URL.Query().Has("watch") {
			if n := expired.Add(-1); n >= 0 {
				gone := `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Expired","code":410}`
				w.Header().Set("Content-Type", runtime.ContentTypeJSON)
				if n%2 == 1 {
					w.WriteHeader(http.StatusGone)
				} else {
					gone = `{"type":"ERROR","object":` + gone + `}`
				}
				_, _ = w.Write([]byte(gone))
				return
			}
		}
		api.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	rc := &rest.Config{Host: srv.URL, BearerToken: "t", QPS: 1000, Burst: 1000}
	mgr, err := ctrl.NewManager(rc, ctrl.Options{Scheme: nodes.Scheme(), Metrics: metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)}})
	if err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Nodes: mgr.GetClient(), Pods: kubernetes.NewForConfigOrDie(rc), MinBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	tunneltest.Run(t, mgr.Start)
	return e
}

func edgeNode(name, autonomy string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge}}}
	if autonomy != "" {
		n.Labels[edgev1.AnnotationAutonomySeconds] = autonomy
	}
	return n
}

// pod has the tolerations that the apiserver gives by default.
func pod(name, node string, change ...func(*corev1.Pod)) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}, Spec: corev1.PodSpec{NodeName: node,
		Tolerations: []corev1.Toleration{tol(corev1.TaintNodeNotReady, 300), tol(corev1.TaintNodeUnreachable, 300)}}}
	for _, f := range change {
		f(p)
	}
	return p
}

// tolerates returns for how long a pod tolerates both taints; -2 is not the same.
func (e *env) tolerates(name string) int64 {
	var p corev1.Pod
	e.api.Get(pods, "default", name, &p)
	var got []int64
	for _, t := range p.Spec.Tolerations {
		got = append(got, ptr.Deref(t.TolerationSeconds, forever))
	}
	if len(got) != 2 || got[0] != got[1] {
		return -2
	}
	return got[0]
}

func (e *env) eventually(name string, seconds int64) {
	e.t.Helper()
	tunneltest.Eventually(e.t, func() bool { return e.tolerates(name) == seconds })
}

func (e *env) count(f func(apitest.Request) bool) (n int) {
	for _, r := range e.api.Requests() {
		if r.Resource == "pods" && f(r) {
			n++
		}
	}
	return n
}

func TestPodsAreLengthened(t *testing.T) {
	api := apitest.New()
	for _, n := range []*corev1.Node{edgeNode("edge-1", ""), edgeNode("edge-2", "3600"), {ObjectMeta: metav1.ObjectMeta{Name: "core-1"}}} {
		api.Put(n)
	}
	optOut := func(p *corev1.Pod) { p.Labels = map[string]string{edgev1.KeyAutonomy: "false"} }
	longer := func(p *corev1.Pod) {
		p.Spec.Tolerations = []corev1.Toleration{tol(corev1.TaintNodeNotReady, 2*day), tol(corev1.TaintNodeUnreachable, 2*day)}
	}
	put := func(suffix string) {
		api.Put(pod("default"+suffix, "edge-1"))
		api.Put(pod("hour"+suffix, "edge-2"))
		api.Put(pod("core"+suffix, "core-1"))
		api.Put(pod("pending"+suffix, ""))
		api.Put(pod("no-node"+suffix, "none"))
		api.Put(pod("opt-out"+suffix, "edge-1", optOut))
		api.Put(pod("longer"+suffix, "edge-2", longer))
	}
	put("-old")
	e := start(t, api, 0)
	check := func(suffix string) {
		t.Helper()
		e.eventually("default"+suffix, forever)
		e.eventually("hour"+suffix, 3600)
	}
	check("-old")
	put("-new")
	check("-new")
	api.Put(pod("pending-new", "edge-1")) // the scheduler binds it
	e.eventually("pending-new", forever)
	for name, want := range map[string]int64{"core-old": 300, "core-new": 300, "pending-old": 300, "no-node-new": 300,
		"opt-out-old": 300, "opt-out-new": 300, "longer-old": 2 * day, "longer-new": 2 * day} {
		if got := e.tolerates(name); got != want {
			t.Errorf("%s: %d, want %d", name, got, want)
		}
	}
	if n := e.count(func(r apitest.Request) bool { return r.Verb == "patch" }); n != 5 {
		t.Errorf("%d patches for 5 pods", n)
	}
	if n := e.count(func(r apitest.Request) bool { return r.Verb == "get" }); n != 0 {
		t.Errorf("%d gets of pods that were just seen", n)
	}
	if n := e.count(func(r apitest.Request) bool { return r.Verb == "list" }); n != 1 {
		t.Errorf("%d lists of pods at a start", n)
	}
}

func TestNodeChanges(t *testing.T) {
	api := apitest.New()
	api.Put(edgeNode("edge-1", "3600"))
	for _, node := range []string{"edge-1", "edge-2", "edge-3"} {
		api.Put(pod("on-"+node, node))
	}
	api.Put(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge-2"}})
	e := start(t, api, 0)
	e.eventually("on-edge-1", 3600)
	api.Put(edgeNode("edge-1", "7200"))
	e.eventually("on-edge-1", 7200)
	api.Put(edgeNode("edge-2", "")) // labelled
	e.eventually("on-edge-2", forever)
	api.Put(edgeNode("edge-3", "")) // new
	e.eventually("on-edge-3", forever)

	api.Put(edgeNode("edge-1", "60"))
	n := 0
	tunneltest.Eventually(t, func() bool { // the first ones may come before the controller sees it
		n++
		name := "later-" + strconv.Itoa(n)
		api.Put(pod(name, "edge-1", func(p *corev1.Pod) { p.Spec.Tolerations = nil }))
		tunneltest.Eventually(t, func() bool { return e.tolerates(name) != -2 })
		return e.tolerates(name) == 60
	})
	if got := e.tolerates("on-edge-1"); got != 7200 {
		t.Errorf("shortened to %d", got)
	}
}

// What a pod has got is never taken back, so a Site's limit counts before it is on the Node.
func TestLimitOfTheSite(t *testing.T) {
	api := apitest.New()
	api.Put(&edgev1.Site{ObjectMeta: metav1.ObjectMeta{Name: "berlin"}, Spec: edgev1.SiteSpec{AutonomySeconds: ptr.To[int64](3600)}})
	api.Put(&edgev1.Site{ObjectMeta: metav1.ObjectMeta{Name: "paris"}})
	for _, site := range []string{"berlin", "paris", "none"} {
		n := edgeNode("edge-"+site, "")
		n.Labels[edgev1.LabelSite] = site
		api.Put(n)
		api.Put(pod(site, n.Name))
	}
	e := start(t, api, 0)
	e.eventually("berlin", 3600)
	e.eventually("paris", forever)
	e.eventually("none", forever)
}

// A patch never undoes what another client did to the tolerations meanwhile.
func TestConflict(t *testing.T) {
	api := apitest.New()
	api.Put(edgeNode("edge-1", "86400"))
	api.Put(pod("p", "edge-1"))
	var once atomic.Bool
	api.Authorize = func(r apitest.Request) bool {
		if r.Verb == "patch" && once.CompareAndSwap(false, true) {
			api.Put(pod("p", "edge-1", func(p *corev1.Pod) { p.Spec.Tolerations[0].TolerationSeconds = nil }))
		}
		return true
	}
	start(t, api, 0)
	tunneltest.Eventually(t, func() bool {
		var p corev1.Pod
		api.Get(pods, "default", "p", &p)
		return p.Spec.Tolerations[0].TolerationSeconds == nil && *p.Spec.Tolerations[1].TolerationSeconds == day
	})
}

func TestListsAgainWhenChangesAreLost(t *testing.T) {
	api := apitest.New()
	api.Put(edgeNode("edge-1", ""))
	api.Put(pod("p", "edge-1"))
	e := start(t, api, 2)
	tunneltest.Eventually(t, func() bool {
		return e.count(func(r apitest.Request) bool { return r.Verb == "list" }) == 3 && e.count(func(r apitest.Request) bool { return r.Verb == "watch" }) == 1
	})
	api.Put(pod("q", "edge-1"))
	e.eventually("p", forever)
	e.eventually("q", forever)
}

func TestListsInPages(t *testing.T) {
	cs := fake.NewClientset()
	cs.PrependReactor("list", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		o := a.(clienttesting.ListActionImpl).ListOptions
		page, _ := strconv.Atoi(o.Continue)
		if o.Limit != 500 || o.FieldSelector != bound {
			return true, nil, apierrors.NewBadRequest("options")
		}
		l := &corev1.PodList{ListMeta: metav1.ListMeta{ResourceVersion: strconv.Itoa(7 + page)}, Items: []corev1.Pod{*pod("p"+o.Continue, "n")}}
		if page < 2 {
			l.Continue = strconv.Itoa(page + 1)
		}
		return true, l, nil
	})
	var got []string
	rv, err := (&Reconciler{Pods: cs}).listPods(t.Context(), func(p *corev1.Pod) error { got = append(got, p.Name); return nil })
	if err != nil || rv != "7" || !slices.Equal(got, []string{"p", "p1", "p2"}) {
		t.Fatal(rv, got, err)
	}
}
