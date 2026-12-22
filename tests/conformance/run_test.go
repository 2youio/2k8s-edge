package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/remotecommand"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/apitest"
)

var edgeTaint = corev1.Taint{Key: labelEdgeRole, Effect: corev1.TaintEffectNoSchedule}

// env is a cluster of two core nodes, two 2k8s-edge nodes of site a and a KubeEdge node.
type env struct {
	*testing.T
	api *apitest.Server
	c   *cluster
	// files are what the suite's pod has in its results; files it does not have cannot be read.
	files map[string][]byte
	// onInterrupt is called when the runner asks the suite to stop.
	onInterrupt func()
}

func newEnv(t *testing.T) *env {
	t.Parallel()
	e := &env{T: t, api: apitest.New(), files: map[string][]byte{logFile: []byte("the log"), junitFile: dryRun(t)}}
	e.api.Users["t"] = authnv1.UserInfo{Username: "operator"}
	srv := httptest.NewServer(e.api)
	t.Cleanup(srv.Close)
	cfg := &rest.Config{Host: srv.URL, BearerToken: "t", QPS: -1}
	e.c = &cluster{kube: kubernetes.NewForConfigOrDie(cfg), dyn: dynamic.NewForConfigOrDie(cfg), flags: "-context dev",
		log: log.New(io.Discard, "", 0), exec: e.exec,
		timing: timing{poll: 5 * time.Millisecond, quick: 5 * time.Millisecond, settle: 100 * time.Millisecond, stop: 5 * time.Second,
			start: 5 * time.Second, gone: 5 * time.Second, lost: 5 * time.Second}}
	e.node("core1", "", nil)
	e.node("core2", "", nil)
	e.edgeNode("edge1", "a", nil, edgeTaint)
	e.edgeNode("edge2", "a", nil, edgeTaint)
	ke := e.node("ke1", "a", map[string]string{labelEdgeRole: ""}, edgeTaint)
	ke.Status.NodeInfo.KubeletVersion = "v1.32.10-kubeedge-v1.23.0"
	e.api.Put(ke)
	for _, ns := range []string{metav1.NamespaceSystem, "shop"} {
		e.namespace(ns, nil, time.Hour)
	}
	return e
}

func (e *env) exec(ctx context.Context, _ string, command []string, stdout io.Writer) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if command[0] == "pkill" {
		if e.onInterrupt == nil {
			return errors.New("no suite")
		}
		e.onInterrupt()
		return nil
	}
	data, ok := e.files[strings.TrimPrefix(command[len(command)-1], resultsDir+"/")]
	if !ok {
		return errors.New("no such file")
	}
	z := gzip.NewWriter(stdout)
	_, _ = z.Write(data)
	return z.Close()
}

func (e *env) edgeNode(name, site string, labels map[string]string, taints ...corev1.Taint) *corev1.Node {
	all := map[string]string{labelEdgeRole: "", edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge}
	maps.Copy(all, labels)
	return e.node(name, site, all, taints...)
}

func (e *env) node(name, site string, labels map[string]string, taints ...corev1.Taint) *corev1.Node {
	labels = maps.Clone(labels)
	if labels == nil {
		labels = map[string]string{}
	}
	labels[corev1.LabelHostname] = name
	if site != "" {
		labels[edgev1.LabelSite] = site
	}
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels, CreationTimestamp: ago(time.Hour)},
		Spec:   corev1.NodeSpec{Taints: taints},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	e.api.Put(n)
	return n
}

func ago(d time.Duration) metav1.Time { return metav1.NewTime(time.Now().Add(-d)) }

func (e *env) namespace(name string, labels map[string]string, age time.Duration) {
	e.api.Put(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels, CreationTimestamp: ago(age)}})
}

func (e *env) pod(ns, name, node, owner string, age time.Duration, tolerations ...corev1.Toleration) {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, CreationTimestamp: ago(age)},
		Spec: corev1.PodSpec{NodeName: node, Tolerations: tolerations, Containers: []corev1.Container{{Name: "c", Image: agnhost.name}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "c", ImageID: "x"}},
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	if owner != "" {
		p.OwnerReferences = []metav1.OwnerReference{{Kind: owner, Name: "o", Controller: ptr.To(true)}}
	}
	e.api.Put(p)
}

// options are those of a quick run on the 2k8s-edge nodes.
func (e *env) options(args ...string) options {
	e.Helper()
	o, err := parseRun(append([]string{"-context", "dev", "-confirm-test-cluster", "dev", "-core-reaches-pods", "yes",
		"-results", e.TempDir()}, args...), io.Discard)
	if err != nil {
		e.Fatal(err)
	}
	return o
}

// state is all nodes, namespaces and the rest, without what every write changes.
func (e *env) state() map[string]any {
	e.Helper()
	out := map[string]any{}
	for _, r := range []schema.GroupVersionResource{
		apitest.Nodes,
		corev1.SchemeGroupVersion.WithResource("namespaces"),
		corev1.SchemeGroupVersion.WithResource("pods"),
		corev1.SchemeGroupVersion.WithResource("serviceaccounts"),
		appsv1.SchemeGroupVersion.WithResource("deployments"),
		rbacv1.SchemeGroupVersion.WithResource("clusterrolebindings"),
		admissionv1.SchemeGroupVersion.WithResource("validatingwebhookconfigurations"),
	} {
		l, err := e.c.dyn.Resource(r).List(context.Background(), metav1.ListOptions{})
		if err != nil {
			e.Fatal(err)
		}
		for _, o := range l.Items {
			o.SetResourceVersion("")
			o.SetGeneration(0)
			if len(o.GetAnnotations()) == 0 {
				o.SetAnnotations(nil)
			}
			out[r.Resource+"/"+o.GetNamespace()+"/"+o.GetName()] = o.Object
		}
	}
	return out
}

func (e *env) same(before map[string]any) {
	e.Helper()
	after := e.state()
	for k := range before {
		if !reflect.DeepEqual(before[k], after[k]) {
			e.Errorf("%s was\n%v\nand is\n%v", k, before[k], after[k])
		}
	}
	for k := range after {
		if before[k] == nil {
			e.Errorf("%s is left", k)
		}
	}
}

// suite plays the suite's pod: it calls f once the pod is there, then ends unless f says not to.
func (e *env) suite(f func(pod *corev1.Pod) (ends bool)) {
	e.background(func(ctx context.Context) (bool, error) {
		l, err := e.c.kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{LabelSelector: keyRun})
		if err != nil || len(l.Items) == 0 {
			return false, nil
		}
		pod := &l.Items[0]
		setState(pod, corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
		e.api.Put(pod)
		if f(pod) {
			e.end(pod)
		}
		return true, nil
	})
}

// background calls f until it reports true or the test ends.
func (e *env) background(f func(context.Context) (bool, error)) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	e.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		_ = every(ctx, time.Millisecond, func() (bool, error) { return f(ctx) })
	}()
}

func (e *env) end(pod *corev1.Pod) {
	setState(pod, corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}})
	e.api.Put(pod)
}

func setState(pod *corev1.Pod, s corev1.ContainerState) {
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: toolsContainer}, {Name: suiteContainer, State: s}}
}

func (e *env) changeNode(name string, f func(*corev1.Node) error) error {
	var n corev1.Node
	e.api.Get(apitest.Nodes, "", name, &n)
	return e.c.changeNode(context.Background(), &n, f)
}

func (e *env) taints(node string) []corev1.Taint {
	var n corev1.Node
	e.api.Get(apitest.Nodes, "", node, &n)
	return n.Spec.Taints
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !f(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Errorf("not in time: %s", what)
			return
		}
	}
}

func TestRunOnEdgeNodes(t *testing.T) {
	e := newEnv(t)
	before := e.state()
	var image string
	var env []corev1.EnvVar
	e.suite(func(pod *corev1.Pod) bool {
		image, env = pod.Spec.Containers[0].Image, pod.Spec.Containers[0].Env
		for _, n := range []string{"edge1", "edge2"} {
			if got := e.taints(n); len(got) != 0 {
				t.Errorf("%s has %v", n, got)
			}
		}
		for _, n := range []string{"core1", "core2"} {
			if got := e.taints(n); len(got) != 1 || got[0].Key != keyRun || "conformance-"+got[0].Value != pod.Namespace {
				t.Errorf("%s has %v", n, got)
			}
		}
		if got := e.taints("ke1"); len(got) != 2 {
			t.Errorf("ke1 has %v", got)
		}
		terms := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
		if len(terms) != 2 || terms[0].MatchFields[0].Values[0] != "core1" || terms[1].MatchFields[0].Values[0] != "core2" {
			t.Errorf("the suite may run on %v", terms)
		}
		e.namespace("pods-1", map[string]string{labelE2ERun: "x"}, 0)
		e.pod("pods-1", "p1", "edge1", "", 0)
		e.pod("pods-1", "p2", "edge2", "", 0)
		e.pod("pods-1", "bound", "core1", "", 0)
		e.pod("shop", "other", "core1", "", 0)
		// A node that joins is closed too.
		e.node("core3", "", nil)
		eventually(t, "core3 is closed", func() bool { return len(e.taints("core3")) == 1 })
		time.Sleep(300 * time.Millisecond) // for the observer to see the pods
		return true
	})
	dir, err := e.c.run(e.options(), nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := loadRun(dir)
	if err != nil {
		t.Fatal(err)
	}
	if image != "registry.k8s.io/conformance:v1.34.0" || r.Kubernetes != "v1.34.0" {
		t.Errorf("suite %s, report %s", image, r.Kubernetes)
	}
	if want := (corev1.EnvVar{Name: "E2E_FOCUS", Value: profiles["quick"].focus}); !slices.Contains(env, want) {
		t.Errorf("environment %v", env)
	}
	if !maps.Equal(r.PodsByNode, map[string]int{"edge1": 1, "edge2": 1, "core1": 1}) || !slices.Equal(r.Elsewhere, []string{"pods-1/bound on core1"}) {
		t.Errorf("pods %v, elsewhere %v", r.PodsByNode, r.Elsewhere)
	}
	text, ok := report(r, nil)
	if !ok || !strings.Contains(text, "nodes: edge1, edge2, site a") || !strings.Contains(text, "27 passed, 0 failed") {
		t.Errorf("report %t:\n%s", ok, text)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, logFile)); string(data) != "the log" {
		t.Errorf("log %q", data)
	}
	after := e.state()
	core3 := after["nodes//core3"].(map[string]any)["spec"].(map[string]any)
	if core3["taints"] != nil {
		t.Errorf("core3 is %v", core3)
	}
	before["nodes//core3"], before["pods/shop/other"] = after["nodes//core3"], after["pods/shop/other"]
	e.same(before)
}

func TestRefusedBeforeAnyChange(t *testing.T) {
	for name, tc := range map[string]struct {
		args  []string
		setUp func(*env)
		want  string
	}{
		"too few nodes": {args: []string{"-profile", "conformance", "-nodes", "edge1"}, want: "needs 2 Ready 2k8s-edge nodes, the cluster has 1"},
		"not ready": {args: []string{"-profile", "conformance"}, want: "edge2 is left out: not Ready", setUp: func(e *env) {
			n := e.edgeNode("edge2", "a", nil)
			n.Status.Conditions = nil
			e.api.Put(n)
		}},
		"other taint": {args: []string{"-nodes", "edge2"}, want: "-lift-taint", setUp: func(e *env) {
			e.edgeNode("edge2", "a", nil, corev1.Taint{Key: "m", Effect: corev1.TaintEffectNoExecute})
		}},
		"control plane": {args: []string{"-target", "core", "-nodes", "core1"}, want: "-lift-taint", setUp: func(e *env) {
			e.node("core1", "", nil, corev1.Taint{Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoSchedule})
		}},
		"wrong kind": {args: []string{"-nodes", "core1"}, want: "core1 is of the kind core"},
		"other edge": {args: []string{"-nodes", "edge3", "-target", "kubeedge"}, want: "edge3 is of the kind other edge", setUp: func(e *env) {
			e.node("edge3", "a", map[string]string{labelEdgeRole: ""})
		}},
		"unknown node":          {args: []string{"-nodes", "edge9"}, want: "no node edge9"},
		"named in another site": {args: []string{"-nodes", "edge1", "-site", "b"}, want: `edge1 is in the site "a", not "b"`},
		"two sites": {want: "in 2 sites", setUp: func(e *env) {
			e.edgeNode("edge3", "b", nil)
		}},
		"no site": {args: []string{"-nodes", "edge3"}, want: "in no site", setUp: func(e *env) {
			e.edgeNode("edge3", "", nil)
		}},
		"mixed filter": {want: "on for some", setUp: func(e *env) {
			e.edgeNode("edge3", "a", map[string]string{edgev1.AnnotationSiteLocal: "false"})
		}},
		"other suite": {want: "another Kubernetes e2e run", setUp: func(e *env) { e.namespace("x", map[string]string{labelE2ERun: "y"}, time.Hour) }},
		"other run": {want: "clean-up -context dev -run old", setUp: func(e *env) {
			e.node("core1", "", nil, runTaint("old"))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			if tc.setUp != nil {
				tc.setUp(e)
			}
			dir, err := e.c.run(e.options(tc.args...), nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) || dir != "" {
				t.Errorf("%q, %v", dir, err)
			}
			for _, r := range e.api.Requests() {
				if r.Verb != "get" && r.Verb != "list" {
					t.Errorf("sent %s", r)
				}
			}
		})
	}
}

func TestInterrupted(t *testing.T) {
	e := newEnv(t)
	before := e.state()
	signals := make(chan os.Signal, 1)
	e.suite(func(pod *corev1.Pod) bool {
		e.namespace("pods-1", map[string]string{labelE2ERun: "x"}, 0)
		e.pod("pods-1", "p1", "edge1", "", 0)
		e.onInterrupt = func() { e.end(pod) }
		signals <- syscall.SIGTERM
		return false
	})
	dir, err := e.c.run(e.options(), signals)
	if err != nil {
		t.Fatal(err)
	}
	e.same(before)
	r, err := loadRun(dir)
	if err != nil {
		t.Fatal(err)
	}
	if text, ok := report(r, nil); ok || !strings.Contains(text, "did not come to its end: interrupted") {
		t.Errorf("report %t:\n%s", ok, text)
	}
}

// The suite does not react: the second signal cuts the wait, not the clean-up.
func TestInterruptedTwice(t *testing.T) {
	e := newEnv(t)
	e.c.stop = time.Hour
	before := e.state()
	signals := make(chan os.Signal, 2)
	e.suite(func(*corev1.Pod) bool {
		e.onInterrupt = func() { signals <- os.Interrupt }
		signals <- os.Interrupt
		return false
	})
	dir, err := e.c.run(e.options(), signals)
	if err != nil {
		t.Fatal(err)
	}
	e.same(before)
	if r, err := loadRun(dir); err != nil || r.Stopped != "interrupted" || r.results != nil {
		t.Errorf("%+v, %v", r, err)
	}
}

func TestSuiteFails(t *testing.T) {
	for name, tc := range map[string]struct {
		suite func(*env, *corev1.Pod)
		want  string
	}{
		"no results":  {func(e *env, p *corev1.Pod) { e.files = nil; e.end(p) }, "no such file"},
		"pod deleted": {func(e *env, p *corev1.Pod) { _ = e.c.stopSuite(context.Background(), p.Namespace) }, "pod is gone"},
		"never starts": {func(e *env, p *corev1.Pod) {
			setState(p, corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}})
			e.api.Put(p)
		}, "ImagePullBackOff"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.c.start = 200 * time.Millisecond
			before := e.state()
			e.suite(func(p *corev1.Pod) bool { tc.suite(e, p); return false })
			dir, err := e.c.run(e.options(), nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v", err)
			}
			e.same(before)
			if r, err := loadRun(dir); err != nil || !strings.Contains(r.Stopped, tc.want) {
				t.Errorf("%+v, %v", r, err)
			}
		})
	}
}

// killed leaves a cluster as a killed run does, and returns its ID.
func (e *env) killed(o options) string {
	e.Helper()
	ctx := context.Background()
	nodes, err := e.c.nodeList(ctx)
	if err != nil {
		e.Fatal(err)
	}
	p, err := choose(nodes, o)
	if err != nil {
		e.Fatal(err)
	}
	const id = "20260101-000000-abcd"
	ns, err := e.c.setUp(ctx, id, time.Hour)
	if err == nil {
		err = e.c.place(ctx, p, id, ns.CreationTimestamp, o)
	}
	if err == nil {
		_, err = e.c.kube.CoreV1().Pods(ns.Name).Create(ctx, suiteManifest(id, p, o, "suite"), metav1.CreateOptions{})
	}
	if err != nil {
		e.Fatal(err)
	}
	return id
}

func webhook(name, namespace string) *admissionv1.ValidatingWebhookConfiguration {
	return &admissionv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: name},
		Webhooks: []admissionv1.ValidatingWebhook{{ClientConfig: admissionv1.WebhookClientConfig{Service: &admissionv1.ServiceReference{Namespace: namespace}}}}}
}

func TestCleanUpAfterKill(t *testing.T) {
	e := newEnv(t)
	e.api.Put(webhook("platform", "shop"))
	e.namespace("old-suite", nil, time.Hour)
	before := e.state()
	id := e.killed(e.options("-site-local", "off"))
	// What the suite went on to do.
	e.namespace("webhook-1", map[string]string{labelE2ERun: "x"}, 0)
	e.pod("webhook-1", "p", "edge1", "", 0)
	e.api.Put(webhook("e2e", "webhook-1"))
	api := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apiregistration.k8s.io/v1", "kind": "APIService",
		"metadata": map[string]any{"name": "v1.example.com"}, "spec": map[string]any{"service": map[string]any{"namespace": "webhook-1"}}}}
	e.api.Put(api)
	if err := e.changeNode("edge1", func(n *corev1.Node) error {
		n.Labels["kubernetes.io/e2e-1"] = "x"
		n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: "kubernetes.io/e2e-evict-taint-key", Effect: corev1.TaintEffectNoExecute})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var n corev1.Node
	e.api.Get(apitest.Nodes, "", "edge2", &n)
	n.Status.Capacity = corev1.ResourceList{suiteResources[0]: resource.MustParse("5"), "cpu": resource.MustParse("1")}
	e.api.Put(&n)
	// Those of nobody's, or of another run.
	e.namespace("later-suite", map[string]string{labelE2ERun: "z"}, -100*time.Hour)
	e.namespace("earlier-suite", map[string]string{labelE2ERun: "z"}, time.Hour)
	e.node("core4", "", nil, runTaint("other"))
	keep := e.state()
	for _, k := range []string{"namespaces//later-suite", "namespaces//earlier-suite", "nodes//core4"} {
		before[k] = keep[k]
	}

	ctx := context.Background()
	if err := e.c.cleanUp(ctx, ""); err == nil || !strings.Contains(err.Error(), id) {
		t.Errorf("got %v", err)
	}
	if err := e.c.cleanUp(ctx, "nope"); err == nil {
		t.Error("an unknown run was undone")
	}
	if !reflect.DeepEqual(keep, e.state()) {
		t.Error("a listing changed something")
	}
	if err := e.c.cleanUp(ctx, id); err != nil {
		t.Fatal(err)
	}
	e.api.Get(apitest.Nodes, "", "edge2", &n)
	if got := n.Status.Capacity; len(got) != 1 || got.Cpu().IsZero() {
		t.Errorf("edge2 has %v", got)
	}
	n.Status.Capacity = nil
	e.api.Put(&n)
	e.same(before)
	if l, err := e.c.dyn.Resource(referring[2].GroupVersionResource).List(ctx, metav1.ListOptions{}); err != nil || len(l.Items) != 0 {
		t.Errorf("API services %v, %v", l, err)
	}
	if err := e.c.cleanUp(ctx, "all"); err != nil || len(e.taints("core4")) != 0 {
		t.Errorf("%v, %v", err, e.taints("core4"))
	}
	if err := e.c.cleanUp(ctx, ""); err != nil {
		t.Errorf("a clean cluster: %v", err)
	}
}

func TestSiteLocalSwitch(t *testing.T) {
	e := newEnv(t)
	n := e.edgeNode("edge2", "a", map[string]string{edgev1.AnnotationSiteLocal: "true"}, edgeTaint)
	before := e.state()
	e.suite(func(*corev1.Pod) bool {
		for _, name := range []string{"edge1", n.Name} {
			e.api.Get(apitest.Nodes, "", name, n)
			if n.Labels[edgev1.AnnotationSiteLocal] != "false" {
				t.Errorf("%s has %v", name, n.Labels)
			}
		}
		return true
	})
	dir, err := e.c.run(e.options("-site-local", "off"), nil)
	if err != nil {
		t.Fatal(err)
	}
	e.same(before)
	if r, _ := loadRun(dir); r.SiteLocal || !strings.Contains(r.title(), "site-local off") {
		t.Errorf("run %+v", r.meta)
	}
}

// A platform pod that came to an edge node while its taint was off does not stay.
func TestMovesStrays(t *testing.T) {
	e := newEnv(t)
	tolerant := corev1.Toleration{Key: labelEdgeRole, Operator: corev1.TolerationOpExists}
	e.pod("shop", "old", "edge1", "ReplicaSet", time.Hour)
	e.pod("shop", "web", "core1", "ReplicaSet", time.Hour)
	e.pod("shop", "pending", "", "ReplicaSet", time.Hour)
	before := e.state()
	e.suite(func(*corev1.Pod) bool {
		e.pod("shop", "stray", "edge1", "ReplicaSet", 0)
		var p corev1.Pod
		e.api.Get(corev1.SchemeGroupVersion.WithResource("pods"), "shop", "pending", &p)
		p.Spec.NodeName, p.Status.StartTime = "edge1", ptr.To(metav1.Now())
		e.api.Put(&p)
		e.pod("shop", "agent", "edge1", "DaemonSet", 0, tolerant)
		e.pod("shop", "bare", "edge1", "", 0)
		e.pod("shop", "static", "edge1", "Node", 0)
		return true
	})
	dir, err := e.c.run(e.options(), nil)
	if err != nil {
		t.Fatal(err)
	}
	after := e.state()
	for _, p := range []string{"agent", "bare", "static"} {
		k := "pods/shop/" + p
		if before[k] = after[k]; after[k] == nil {
			t.Errorf("%s was deleted", p)
		}
	}
	delete(before, "pods/shop/pending")
	e.same(before)
	r, _ := loadRun(dir)
	if !slices.Equal(r.Moved, []string{"shop/pending from edge1", "shop/stray from edge1"}) {
		t.Errorf("moved %v", r.Moved)
	}
	if !strings.Contains(strings.Join(r.Notes, "\n"), "1 pods of the platform would start on a target node, if at all, should they restart during the run: shop/web") {
		t.Errorf("notes %q", r.Notes)
	}
}

// guard is a controller that puts the edge taint back, as long as its Deployment has replicas.
func (e *env) guard() {
	e.api.Put(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "guard"},
		Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](2)}, Status: appsv1.DeploymentStatus{Replicas: 2, ObservedGeneration: 1}})
	e.background(func(ctx context.Context) (bool, error) {
		d, err := e.c.kube.AppsV1().Deployments("shop").Get(ctx, "guard", metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		if d.Status.Replicas != *d.Spec.Replicas {
			d.Status.Replicas, d.Status.ObservedGeneration = *d.Spec.Replicas, d.Generation
			_, _ = e.c.kube.AppsV1().Deployments("shop").UpdateStatus(ctx, d, metav1.UpdateOptions{})
		}
		if *d.Spec.Replicas > 0 {
			_ = e.changeNode("edge1", func(n *corev1.Node) error {
				if !hasTaint(n, edgeTaint) {
					n.Spec.Taints = append(n.Spec.Taints, edgeTaint)
				}
				return nil
			})
		}
		return false, nil
	})
}

func TestTaintComesBack(t *testing.T) {
	e := newEnv(t)
	e.guard()
	dir, err := e.c.run(e.options(), nil)
	if err == nil || !strings.Contains(err.Error(), "node-role.kubernetes.io/edge:NoSchedule on edge1") || !strings.Contains(err.Error(), "-pause") {
		t.Errorf("got %v", err)
	}
	if r, err := loadRun(dir); err != nil || r.Stopped == "" {
		t.Errorf("%+v, %v", r, err)
	}
	if got := e.taints("core1"); len(got) != 0 {
		t.Errorf("core1 has %v", got)
	}
}

// A taint that comes back later ends the run: the tests' pods could go nowhere.
func TestTaintComesBackLater(t *testing.T) {
	e := newEnv(t)
	before := e.state()
	e.suite(func(pod *corev1.Pod) bool {
		e.onInterrupt = func() { e.end(pod) }
		if err := e.changeNode("edge1", func(n *corev1.Node) error {
			n.Spec.Taints = append(n.Spec.Taints, edgeTaint)
			return nil
		}); err != nil {
			t.Error(err)
		}
		return false
	})
	dir, err := e.c.run(e.options(), nil)
	if !errors.Is(err, errClosed) {
		t.Errorf("got %v", err)
	}
	e.same(before)
	if r, err := loadRun(dir); err != nil || r.Stopped == "" || r.results == nil {
		t.Errorf("stopped %q, %d results, %v", r.Stopped, len(r.results), err)
	}
}

// What the tests left outside their namespaces is found by these, so they must stay for the next try.
func TestUndoKeepsNamespacesOfReferences(t *testing.T) {
	e := newEnv(t)
	before := e.state()
	refuse := true
	e.api.Authorize = func(r apitest.Request) bool {
		return !(refuse && r.Verb == "delete" && r.Resource == "validatingwebhookconfigurations")
	}
	id := e.killed(e.options())
	e.namespace("webhook-1", map[string]string{labelE2ERun: "x"}, 0)
	e.api.Put(webhook("e2e", "webhook-1"))
	if err := e.c.cleanUp(context.Background(), id); err == nil {
		t.Error("no error")
	}
	refuse = false
	if err := e.c.cleanUp(context.Background(), id); err != nil {
		t.Error(err)
	}
	e.same(before)
}

func TestPause(t *testing.T) {
	e := newEnv(t)
	e.guard()
	e.suite(func(*corev1.Pod) bool { return true })
	if _, err := e.c.run(e.options("-pause", "shop/guard"), nil); err != nil {
		t.Fatal(err)
	}
	d, err := e.c.kube.AppsV1().Deployments("shop").Get(context.Background(), "guard", metav1.GetOptions{})
	if err != nil || *d.Spec.Replicas != 2 || len(d.Labels)+len(d.Annotations) != 0 {
		t.Errorf("%+v, %v", d, err)
	}
	if got := e.taints("edge1"); !slices.Equal(got, []corev1.Taint{edgeTaint}) {
		t.Errorf("edge1 has %v", got)
	}
}

// The run's namespace stays when something cannot be undone, so that a later clean-up can go on.
func TestUndoFails(t *testing.T) {
	e := newEnv(t)
	before := e.state()
	refuse := true
	e.api.Authorize = func(r apitest.Request) bool {
		return !(refuse && r.Verb == "delete" && r.Resource == "clusterrolebindings")
	}
	id := e.killed(e.options())
	if err := e.c.cleanUp(context.Background(), id); err == nil {
		t.Fatal("no error")
	}
	if got := e.taints("core1"); len(got) != 0 {
		t.Errorf("core1 has %v", got)
	}
	refuse = false
	if err := e.c.cleanUp(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	e.same(before)
}

func TestSuiteArgs(t *testing.T) {
	got := suiteArgs(&plan{others: make([]corev1.Node, 2)}, []string{"--dns-domain=example.org"})
	if got != "--non-blocking-taints=conformance.2you.io/run --allowed-not-ready-nodes=2 --dns-domain=example.org" {
		t.Errorf("got %s", got)
	}
}

func TestFetchCutStream(t *testing.T) {
	c := &cluster{exec: func(_ context.Context, _ string, _ []string, w io.Writer) error {
		var b bytes.Buffer
		z := gzip.NewWriter(&b)
		_, _ = z.Write(bytes.Repeat([]byte("x"), 1000))
		_ = z.Close()
		_, err := w.Write(b.Bytes()[:b.Len()-6])
		return err
	}}
	if err := c.fetch(context.Background(), "ns", "f", io.Discard); err == nil {
		t.Error("a cut stream passed")
	}
}

// exec itself, against a server that speaks the apiserver's protocol.
func TestPodExec(t *testing.T) {
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{remotecommand.StreamProtocolV5Name}})
		if err != nil {
			t.Error(err)
			return
		}
		query = r.URL.RequestURI()
		ctx := context.Background()
		_ = ws.Write(ctx, websocket.MessageBinary, append([]byte{1}, "hello"...))
		_ = ws.Write(ctx, websocket.MessageBinary, append([]byte{3}, `{"status":"Success"}`...))
		_ = ws.Close(websocket.StatusNormalClosure, "")
	}))
	defer srv.Close()
	cfg := &rest.Config{Host: srv.URL}
	var out bytes.Buffer
	err := podExec(cfg, kubernetes.NewForConfigOrDie(cfg))(context.Background(), "ns", []string{"gzip", "-c"}, &out)
	if err != nil || out.String() != "hello" {
		t.Errorf("%q, %v", out.String(), err)
	}
	if query != "/api/v1/namespaces/ns/pods/suite/exec?command=gzip&command=-c&container=tools&stdout=true" {
		t.Errorf("asked %s", query)
	}
}

func TestConnect(t *testing.T) {
	file := filepath.Join(t.TempDir(), "k")
	if err := os.WriteFile(file, []byte(`{"apiVersion":"v1","kind":"Config","clusters":[{"name":"c","cluster":{"server":"http://127.0.0.1:1"}}],`+
		`"contexts":[{"name":"dev","context":{"cluster":"c"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := connect(file, "dev", log.New(io.Discard, "", 0))
	if err != nil || c.flags != "-kubeconfig "+file+" -context dev" {
		t.Errorf("%+v, %v", c, err)
	}
	if _, err = connect(file, "prod", nil); err == nil {
		t.Error("connected to a context that is not there")
	}
}

func TestWarnsOfUnreadySystemPods(t *testing.T) {
	e := newEnv(t)
	e.api.Put(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceSystem, Name: "dns"}, Status: corev1.PodStatus{Phase: corev1.PodPending}})
	m, _, err := e.c.prepare(context.Background(), e.options())
	if err != nil || !strings.Contains(strings.Join(m.Notes, "\n"), "10 minutes: dns") {
		t.Errorf("%+v, %v", m, err)
	}
}

func TestNotAllowedToStart(t *testing.T) {
	e := newEnv(t)
	before := e.state()
	e.api.Authorize = func(r apitest.Request) bool { return r.Verb == "get" || r.Verb == "list" }
	_, err := e.c.run(e.options(), nil)
	if !errors.Is(err, errUnchanged) || strings.Contains(err.Error(), "not put back") {
		t.Errorf("got %v", err)
	}
	e.same(before)
}

func TestLongestAutonomy(t *testing.T) {
	node := func(seconds string) corev1.Node {
		n := corev1.Node{}
		if seconds != "" {
			n.Annotations = map[string]string{edgev1.AnnotationAutonomySeconds: seconds}
		}
		return n
	}
	for _, c := range []struct {
		nodes []corev1.Node
		want  *int64
	}{
		{[]corev1.Node{node("300"), node("60")}, ptr.To[int64](300)},
		{[]corev1.Node{node("60"), node("300")}, ptr.To[int64](300)},
		{[]corev1.Node{node("300"), node("")}, nil},
	} {
		if got := longestAutonomy(c.nodes); !ptr.Equal(got, c.want) {
			t.Errorf("%v: %v", c.nodes, got)
		}
	}
}
