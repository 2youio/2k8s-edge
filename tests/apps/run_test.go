package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	authnv1 "k8s.io/api/authentication/v1"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/apitest"
	"github.com/2youio/2k8s-edge/tests/internal/target"
)

var (
	deployments  = appsv1.SchemeGroupVersion.WithResource("deployments")
	clusterRoles = rbacv1.SchemeGroupVersion.WithResource("clusterroles")
	webhookKind  = admissionv1.SchemeGroupVersion.WithResource("validatingwebhookconfigurations")
)

const fakeDigest = "@sha256:7e4453d5b75226300a567e6b7b865d8c0da503d1550bbf5cd57849d69c8d9d4c"

const appYAML = `
name: shop
version: 1.0.0
source: {repo: https://example.org/shop, commit: 33474b711d73750e9b912e0a4f5daf22cb9aff4d}
machine: ci
namespaces: [shop-*]
objects: [test-*]
install: [{script: install.sh}]
suite: {image: example.org/suite` + fakeDigest + `, run: suite.sh, limit: 1m}
client: {image: example.org/curl` + fakeDigest + `}
smoke: smoke.sh
outage: {serves: [deploy/shop], change: change.sh, allHosts: true}
`

// world is a cluster of a core node and two edge nodes with their hosts, and a Docker that runs the scripts of one app.
type world struct {
	*testing.T
	api    *apitest.Server
	c      *cluster
	corpus string

	mu         sync.Mutex
	containers map[string][]container // by node
	cut        bool
	data       string
	deaf       string // the node without an answer, since a host restarted
	began      time.Time
	done       []string // what the link and the scripts were told to do

	// What is wrong with the app.
	forgets bool
	policy  corev1.PullPolicy
	// suite returns the tests that fail, of a run on these nodes; only is what it was asked for.
	suite func(try int, nodes, only string) []string
	tries int
	// install is called at the end of it.
	onInstall func()
	onSuite   func(context.Context)
	// leftover: a container of a killed run is there.
	leftover bool
}

func newWorld(t *testing.T) *world {
	t.Parallel()
	w := &world{T: t, api: apitest.New(), corpus: filepath.Join(t.TempDir(), "corpus"), containers: map[string][]container{}, policy: corev1.PullIfNotPresent,
		began: time.Now(), suite: func(int, string, string) []string { return nil }}
	w.api.Users["t"] = authnv1.UserInfo{Username: "operator"}
	srv := httptest.NewServer(w.api)
	t.Cleanup(srv.Close)
	cfg := &rest.Config{Host: srv.URL, BearerToken: "t", QPS: -1}
	w.c = &cluster{Cluster: &target.Cluster{Kube: kubernetes.NewForConfigOrDie(cfg), Dyn: dynamic.NewForConfigOrDie(cfg), Flags: "-context dev",
		Log: log.New(io.Discard, "", 0), Timing: target.Timing{Quick: 2 * time.Millisecond, Settle: 10 * time.Millisecond, Gone: 5 * time.Second}},
		conf: cfg, exec: w.exec, timing: timing{ready: 5 * time.Second, finish: 200 * time.Millisecond, script: 5 * time.Second,
			offlineLimit: 200 * time.Millisecond, onlineLimit: 5 * time.Second, look: 5 * time.Millisecond}}
	for _, n := range []string{"core1", "edge1", "edge2"} {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n, Labels: map[string]string{corev1.LabelHostname: n}}}
		if n != "core1" {
			node.Labels[edgev1.LabelEdgeRole], node.Labels[edgev1.LabelEdgeAgent], node.Labels[edgev1.LabelSite] = "", edgev1.EdgeAgent2k8sEdge, "a"
			node.Annotations = map[string]string{edgev1.AnnotationVersion: `{"kubelet":"v1.34.0","kubeApi":"v9"}`}
			node.Spec.Taints = []corev1.Taint{{Key: edgev1.LabelEdgeRole, Effect: corev1.TaintEffectNoSchedule}}
		}
		w.api.Put(node)
	}
	w.heartbeat()
	w.api.Put(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}})
	w.api.Put(&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "admin"}})
	w.start("edge1", "kube-system", "net", "net")
	w.app("shop", appYAML)
	w.background(w.kubelet)
	return w
}

func (w *world) app(name, text string) {
	dir := filepath.Join(w.corpus, name)
	for f, data := range map[string]string{appFile: text, "install.sh": "", "suite.sh": "", "smoke.sh": "", "change.sh": ""} {
		if err := errors.Join(os.MkdirAll(dir, 0o755), os.WriteFile(filepath.Join(dir, f), []byte(data), 0o644)); err != nil {
			w.Fatal(err)
		}
	}
}

func (w *world) background(f func()) {
	stop, done := make(chan struct{}), make(chan struct{})
	w.Cleanup(func() { close(stop); <-done })
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
				f()
			}
		}
	}()
}

func (w *world) heartbeat() {
	for _, n := range []string{"core1", "edge1", "edge2"} {
		apitest.Edit(w.api, apitest.Nodes, "", n, func(n *corev1.Node) {
			n.Status.Conditions = []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastHeartbeatTime: metav1.NewTime(time.Now().Add(2 * time.Second))},
				{Type: edgev1.ConditionEdgeConnected, Status: corev1.ConditionTrue}}
		})
	}
}

// kubelet makes the pods of Deployments, and starts pods. The link stops it.
func (w *world) kubelet() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cut {
		return
	}
	pods := apitest.List[corev1.Pod](w.api, apitest.Pods)
	for _, d := range apitest.List[appsv1.Deployment](w.api, deployments) {
		if d.DeletionTimestamp == nil && !slices.ContainsFunc(pods, func(p corev1.Pod) bool { return p.Labels["app"] == d.Name }) {
			w.api.Put(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: d.Namespace, Name: d.Name + "-" + string(uuid.NewUUID())[:5], Labels: map[string]string{"app": d.Name}},
				Spec: corev1.PodSpec{NodeName: w.open(), Containers: []corev1.Container{{Name: "c", Image: "i", ImagePullPolicy: w.policy}}}})
		}
	}
	for _, p := range apitest.List[corev1.Pod](w.api, apitest.Pods) {
		if p.Status.Phase == corev1.PodRunning {
			continue
		}
		for _, k := range p.Spec.Containers {
			w.start(p.Spec.NodeName, p.Namespace, string(p.UID), k.Name)
		}
		apitest.Edit(w.api, apitest.Pods, p.Namespace, p.Name, func(p *corev1.Pod) {
			p.Status.Phase = corev1.PodRunning
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		})
	}
}

// open is a node without a taint.
func (w *world) open() string {
	for _, n := range apitest.List[corev1.Node](w.api, apitest.Nodes) {
		if len(n.Spec.Taints) == 0 {
			return n.Name
		}
	}
	w.Error("no node is open to pods")
	return ""
}

func (w *world) start(node, namespace, pod, name string) {
	k := container{ID: string(uuid.NewUUID()), State: "CONTAINER_RUNNING",
		Labels: map[string]string{"io.kubernetes.pod.uid": pod, "io.kubernetes.pod.namespace": namespace}}
	k.Metadata.Name = name
	w.containers[node] = append(w.containers[node], k)
}

// restart gives the containers of a node new IDs, all without ids.
func (w *world) restart(node string, ids ...string) {
	for i, k := range w.containers[node] {
		if len(ids) == 0 || slices.Contains(ids, k.ID) {
			w.containers[node][i].ID = string(uuid.NewUUID())
		}
	}
}

// ask is the smoke script, api.sh and cat in a client.
func (w *world) ask(node string, command []string, stdout io.Writer) error {
	switch {
	case command[0] == "cat":
		for t := w.began; t.Before(time.Now()); t = t.Add(time.Second) {
			fmt.Fprintln(stdout, t.Unix())
		}
	case command[1] == "/scripts/api.sh":
		fmt.Fprint(stdout, map[bool]string{true: "200", false: "404"}[w.api.Get(apitest.ConfigMaps, "shop", command[2], &corev1.ConfigMap{})])
	case w.deaf != "" && node == w.deaf:
		return errors.New("no answer")
	case command[2] == "write":
		w.data = command[3]
	case command[2] == "check" && command[3] != w.data:
		return errors.New("no data")
	}
	return nil
}

func (w *world) exec(_ context.Context, _, pod, _ string, command []string, stdout, _ io.Writer) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cut {
		return errors.New("no way to the node")
	}
	return w.ask(strings.TrimPrefix(pod, clientName+"-"), command, stdout)
}

func (w *world) command(ctx context.Context, stdout, _ io.Writer, name string, args ...string) error {
	if name == "docker" {
		if args[0] == "ps" && w.leftover && !strings.HasSuffix(args[3], "-core") {
			fmt.Fprintln(stdout, "1f2e")
		}
		return w.docker(ctx, args)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if args[0] != "crictl" {
		w.done = append(w.done, strings.Join(args, " "))
	}
	switch args[0] {
	case "cut":
		w.cut = true
	case "restore":
		w.cut, w.deaf = false, ""
		w.heartbeat()
	case "load":
		w.done[len(w.done)-1] = "load " + args[1]
	case "restart-host":
		w.restart(args[1])
		// The pod of the app is on edge1.
		if args[1] == "edge1" {
			w.deaf = "edge2"
		}
		if w.forgets {
			w.data = ""
		}
	case "crictl":
		switch args[2] {
		case "ps":
			return json.NewEncoder(stdout).Encode(map[string]any{"containers": w.containers[args[1]]})
		case "stop":
			w.restart(args[1], args[5:]...)
		case "exec":
			return w.ask(args[1], args[4:], stdout)
		}
	}
	return nil
}

func (w *world) docker(ctx context.Context, args []string) error {
	if args[0] == "build" || args[0] == "save" {
		w.done = append(w.done, args[0])
		return nil
	}
	if args[0] != "run" {
		w.leftover = w.leftover && !slices.Equal(args, []string{"rm", "-f", "1f2e"})
		return nil
	}
	env := map[string]string{}
	var results string
	for i, a := range args {
		if k, v, ok := strings.Cut(a, "="); ok && args[i-1] == "-e" {
			env[k] = v
		}
		if dir, ok := strings.CutSuffix(a, ":/results"); ok {
			results = dir
		}
	}
	i := slices.IndexFunc(args, func(a string) bool {
		return strings.HasPrefix(a, "/app/") || strings.HasPrefix(a, "/common/") || strings.HasPrefix(a, "/runner/")
	})
	w.mu.Lock()
	w.done = append(w.done, strings.Join(args[i:], " "))
	w.mu.Unlock()
	switch strings.Join(args[i:], " ") {
	case "/app/install.sh install":
		w.installed()
	case "/app/install.sh uninstall":
		w.api.Delete(deployments, "shop", "shop")
		// It forgets its webhook and its role.
	case "/app/suite.sh", "/runner/suite-pod.sh":
		if w.onSuite != nil {
			w.onSuite(ctx)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		only := ""
		if f := env["ONLY"]; f != "" {
			data, err := os.ReadFile(filepath.Join(results, strings.TrimPrefix(f, "/results")))
			if err != nil {
				return err
			}
			only = strings.TrimSpace(string(data))
		}
		w.tries++
		return writeJUnit(filepath.Join(results, strings.TrimPrefix(env["RESULTS"], "/results"), "junit.xml"), w.suite(w.tries, env["NODES"], only))
	}
	return nil
}

func writeJUnit(file string, failed []string) error {
	var b strings.Builder
	b.WriteString("<testsuites><testsuite>")
	for _, t := range []string{"buys", "sells"} {
		fmt.Fprintf(&b, `<testcase name="[It] %s">`, t)
		if slices.Contains(failed, t) {
			b.WriteString(`<failure message="broken"/>`)
		}
		b.WriteString("</testcase>")
	}
	b.WriteString(`<testcase name="[It] rents"><skipped/></testcase><testcase name="[BeforeSuite]"/></testsuite></testsuites>`)
	if err := os.WriteFile(file, []byte(b.String()), 0o644); err != nil || len(failed) == 0 {
		return err
	}
	return errors.New("exit code 1")
}

func (w *world) installed() {
	one := int32(1)
	w.api.Put(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "shop"},
		Spec:   appsv1.DeploymentSpec{Replicas: &one, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "shop"}}},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 9, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1}})
	w.api.Put(&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "shop"}})
	w.api.Put(&admissionv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "shop"}})
	w.api.Put(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop-more"}})
	if w.onInstall != nil {
		w.onInstall()
	}
}

// state is all that a run could change, without what every write changes.
func (w *world) state() map[string]any {
	w.Helper()
	out := map[string]any{}
	for _, r := range []schema.GroupVersionResource{apitest.Nodes, apitest.Pods, apitest.ConfigMaps, deployments, clusterRoles, webhookKind,
		corev1.SchemeGroupVersion.WithResource("namespaces")} {
		l, err := w.c.Dyn.Resource(r).List(context.Background(), metav1.ListOptions{})
		if err != nil {
			w.Fatal(err)
		}
		for _, o := range l.Items {
			o.SetResourceVersion("")
			o.SetGeneration(0)
			delete(o.Object, "status")
			out[r.Resource+"/"+o.GetNamespace()+"/"+o.GetName()] = o.Object
		}
	}
	return out
}

func (w *world) same(before map[string]any) {
	w.Helper()
	after := w.state()
	for k := range before {
		if !reflect.DeepEqual(before[k], after[k]) {
			w.Errorf("%s was\n%v\nand is\n%v", k, before[k], after[k])
		}
	}
	for k := range after {
		if before[k] == nil {
			w.Errorf("%s is left", k)
		}
	}
}

func (w *world) options(args ...string) options {
	w.Helper()
	o, err := parseRun(append([]string{"-context", "dev", "-confirm-test-cluster", "dev", "-corpus", w.corpus, "-results", w.TempDir(),
		"-cache", w.TempDir()}, args...), io.Discard)
	if err != nil {
		w.Fatal(err)
	}
	o.command = w.command
	return o
}

// run runs the app and returns its report.
func (w *world) run(ctx context.Context, args ...string) (string, bool) {
	w.Helper()
	before := w.state()
	a, err := loadApp(filepath.Join(w.corpus, "shop"))
	if err != nil {
		w.Fatal(err)
	}
	var out bytes.Buffer
	ok, err := w.c.runApps(ctx, []*app{a}, w.options(args...), &out)
	if err != nil {
		w.Errorf("the runner: %v", err)
	}
	w.same(before)
	return out.String(), ok
}

func (w *world) wants(text string, parts ...string) {
	w.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			w.Errorf("no %q in\n%s", p, text)
		}
	}
}

func replaced(t *testing.T, s, old, by string) string {
	t.Helper()
	if !strings.Contains(s, old) {
		t.Fatalf("no %q", old)
	}
	return strings.Replace(s, old, by, 1)
}

func TestRun(t *testing.T) {
	w := newWorld(t)
	text, ok := w.run(t.Context(), "-link", "link")
	if !ok {
		t.Error("the run failed")
	}
	w.wants(text, "# shop 1.0.0: passed", "2k8s-edge v9", "2k8s-edge nodes: edge1, edge2, site a", "- smoke: passed", "- outage: passed", "- suite: passed",
		"| outage: the services of host 2 restart | passed |", "| outage: the network's pods on host 1 die | passed |", "| outage: all hosts restart at once | passed |",
		"| outage: no pod was replaced | passed |", "| outage: what the core deleted is gone | passed |", "## Skipped by the suite (1)",
		"## No answer on other nodes, as pods that restart offline have new addresses (3)\n\n- outage: host 1 restarts: clients on edge2")
	want := []string{"/app/install.sh install", "cut", "restart-services edge1", "restart-services edge2", "restart-host edge1", "restart-host edge2",
		"restart-host edge1", "restart-host edge2", "restore", "/app/change.sh", "restore", "/app/suite.sh", "restore", "/app/install.sh uninstall"}
	got := slices.Clone(w.done)
	slices.Sort(got[6:8]) // at once
	if !slices.Equal(got, want) {
		t.Errorf("did\n%v\nnot\n%v", got, want)
	}
}

func TestImagesPodsAndABriefOutage(t *testing.T) {
	w := newWorld(t)
	for f, data := range map[string]string{"images/probe/Dockerfile": "", "common/change.sh": ""} {
		f = filepath.Join(w.corpus, "..", f)
		if err := errors.Join(os.MkdirAll(filepath.Dir(f), 0o755), os.WriteFile(f, []byte(data), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	text := replaced(t, appYAML, "image: example.org/suite"+fakeDigest, "image: probe, pod: true")
	w.app("shop", replaced(t, text, "change: change.sh, allHosts: true", "change: common/change.sh, brief: true"))
	out, ok := w.run(t.Context(), "-link", "link")
	if !ok {
		t.Error("the run failed")
	}
	w.wants(out, "- outage: passed", "- suite: passed", "| outage: a brief one: the app has the changes | passed |")
	want := []string{"build", "save", "load edge1", "load edge2", "/app/install.sh install", "cut", "/common/change.sh meanwhile", "restore", "/common/change.sh after", "cut"}
	if len(w.done) < len(want) || !slices.Equal(w.done[:len(want)], want) || !slices.Contains(w.done, "/runner/suite-pod.sh") {
		t.Errorf("did\n%v\nnot\n%v", w.done, want)
	}
	out, _ = w.run(t.Context())
	w.wants(out, "a way to load its images onto the nodes")
}

func TestBrokenApps(t *testing.T) {
	for name, tc := range map[string]struct {
		breaks func(*world)
		want   []string
		uncut  bool
	}{
		"forgets its data": {breaks: func(w *world) { w.forgets = true },
			want: []string{"- outage: FAILED", "- smoke: passed", "- suite: passed", "outage: host 1 restarts: ", "the app does not answer with its data"}},
		"pulls always": {breaks: func(w *world) { w.policy = corev1.PullAlways }, uncut: true,
			want: []string{"- outage: FAILED", "outage: images are on the nodes: c of shop-", "imagePullPolicy Always"}},
		"excepted": {breaks: func(w *world) {
			w.forgets = true
			w.app("shop", appYAML+`exceptions: [{reason: it has no volume, decision: D1, tests: ["outage: host 1 restarts", "outage: host 2 restarts",
  "outage: all hosts restart at once", "outage: the link is back", sells, lends]}]`)
		}, want: []string{"- outage: passed, 4 excepted", "outage: host 1 restarts: it has no volume (D1)",
			"## Exceptions no longer needed (1)\n\n- sells", "## Exceptions for tests there are not (1)\n\n- lends"}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			tc.breaks(w)
			text, ok := w.run(t.Context(), "-link", "link")
			if ok != (name == "excepted") {
				t.Errorf("the run is good: %t", ok)
			}
			w.wants(text, tc.want...)
			if slices.Contains(w.done, "cut") == tc.uncut || !slices.Contains(w.done, "/runner/state.sh outage shop shop-more") {
				t.Errorf("did %v", w.done)
			}
		})
	}
}

func TestSuite(t *testing.T) {
	sells := []string{"sells"}
	for name, tc := range map[string]struct {
		suite func(try int, nodes, only string) []string
		ok    bool
		want  []string
	}{
		"second time": {ok: true, want: []string{"- suite: passed", "## Passed the second time (1)\n\n- sells (passed the second time; first: broken)"},
			suite: func(try int, _, _ string) []string { return sells[:max(0, 2-try)] }},
		"edge only": {want: []string{"- suite: FAILED", "- sells: broken (on the edge only)", "- core nodes: core1"},
			suite: func(_ int, nodes, _ string) []string {
				if nodes == "core1" {
					return nil
				}
				return sells
			}},
		"core too": {want: []string{"- sells: broken (on core nodes too)"},
			suite: func(try int, _, only string) []string {
				if (try == 1) != (only == "") || try > 1 && only != "sells" {
					t.Errorf("try %d is of %q", try, only)
				}
				return sells
			}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.suite = tc.suite
			text, ok := w.run(t.Context(), "-ways", "suite")
			if ok != tc.ok {
				t.Errorf("the run is good: %t", ok)
			}
			w.wants(text, tc.want...)
		})
	}
}

func TestClosedNodeEndsTheRun(t *testing.T) {
	w := newWorld(t)
	w.onSuite = func(ctx context.Context) {
		apitest.Edit(w.api, apitest.Nodes, "", "edge1", func(n *corev1.Node) {
			n.Spec.Taints = []corev1.Taint{{Key: edgev1.LabelEdgeRole, Effect: corev1.TaintEffectNoSchedule}}
		})
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
		}
	}
	before := w.state()
	a, err := loadApp(filepath.Join(w.corpus, "shop"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.c.runApps(t.Context(), []*app{a}, w.options("-ways", "suite"), io.Discard); !errors.Is(err, target.ErrClosed) {
		t.Errorf("error %v", err)
	}
	w.same(before)
}

func TestInterruptedRunIsUndone(t *testing.T) {
	w := newWorld(t)
	ctx, cancel := context.WithCancelCause(t.Context())
	w.onSuite = func(context.Context) { cancel(errInterrupted) }
	text, ok := w.run(ctx, "-ways", "suite")
	if ok {
		t.Error("the run is good")
	}
	w.wants(text, "FAILED", "did not come to its end: interrupted")
}

func TestKilledRunIsUndone(t *testing.T) {
	w := newWorld(t)
	before := w.state()
	o := w.options("-link", "link")
	a, err := loadApp(filepath.Join(w.corpus, "shop"))
	if err != nil {
		t.Fatal(err)
	}
	// A panic in place of SIGKILL would run the deferred clean-up, so this is a run by hand.
	ctx, id := t.Context(), target.NewID(true)+onCoreSuffix
	inv, err := w.c.takeInventory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ns, err := w.c.Kube.CoreV1().Namespaces().Create(ctx, runNamespace(a, id), metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := w.c.plan(ctx, target.Edge, o, a)
	if err != nil {
		t.Fatal(err)
	}
	b, l, err := w.c.tools(a, o, id, t.TempDir(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err = errors.Join(w.c.keepInventory(ctx, id, inv), w.c.Place(ctx, plan, id, ns.CreationTimestamp), w.c.install(ctx, a, b, id), l.do(ctx, "cut")); err != nil {
		t.Fatal(err)
	}
	if err = w.c.Free(ctx); err == nil || !strings.Contains(err.Error(), "apps clean-up -context dev -run "+id) {
		t.Errorf("another run may start: %v", err)
	}
	w.leftover = true
	if err = w.c.cleanUp(ctx, o, "all"); err != nil {
		t.Fatal(err)
	}
	w.same(before)
	if w.cut || w.leftover {
		t.Errorf("the link is cut: %t, a container is left: %t", w.cut, w.leftover)
	}
}

func TestWhatOthersMadeIsLeft(t *testing.T) {
	w := newWorld(t)
	later := metav1.NewTime(time.Now().Add(time.Hour))
	w.onSuite = func(context.Context) {
		w.api.Put(&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "others", CreationTimestamp: later}})
		w.api.Put(&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "test-x7", CreationTimestamp: later}})
		w.api.Put(&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "a test's", CreationTimestamp: later},
			Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "x", Namespace: "shop"}}})
		// A kubelet's, and one that the app's file names.
		for _, name := range []string{"csr-1", "test-csr"} {
			w.api.Put(&certv1.CertificateSigningRequest{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: later}})
		}
	}
	before := w.state()
	a, err := loadApp(filepath.Join(w.corpus, "shop"))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err = w.c.runApps(t.Context(), []*app{a}, w.options("-ways", "suite"), &out); err != nil {
		t.Fatal(err)
	}
	w.wants(out.String(), "clusterroles.rbac.authorization.k8s.io others was made during the run and is left")
	after := w.state()
	before["clusterroles//others"] = after["clusterroles//others"]
	w.same(before)
	if l := apitest.List[rbacv1.ClusterRoleBinding](w.api, rbacv1.SchemeGroupVersion.WithResource("clusterrolebindings")); len(l) > 0 {
		t.Errorf("left: %s", l[0].Name)
	}
	if l := apitest.List[certv1.CertificateSigningRequest](w.api, apitest.CSRs); len(l) != 1 || l[0].Name != "csr-1" || strings.Contains(out.String(), "csr-1") {
		t.Errorf("certificate requests: %d, and the report:\n%s", len(l), out.String())
	}
}

func TestNeedsAndWays(t *testing.T) {
	w := newWorld(t)
	w.app("shop", replaced(t, appYAML, "install:", "needs: [volumes, device]\nnodes: 3\ninstall:"))
	text, ok := w.run(t.Context())
	if !ok || len(w.done) > 0 {
		t.Errorf("good: %t, did %v", ok, w.done)
	}
	w.wants(text, "# shop 1.0.0: skipped", "the cluster lacks volumes", "lacks device", "lacks 3 nodes, there are 2", "not run: outage: not told how to cut the link")

	w.api.Put(&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "d", Annotations: map[string]string{"storageclass.kubernetes.io/is-default-class": "true"}}})
	w.app("shop", replaced(t, appYAML, "install:", "needs: [volumes, device]\ninstall:"))
	text, ok = w.run(t.Context(), "-has", "device")
	if !ok || slices.Contains(w.done, "cut") {
		t.Errorf("good: %t, did %v", ok, w.done)
	}
	w.wants(text, "# shop 1.0.0: passed", "- smoke: passed", "- not run: outage")
}

func TestInstallFails(t *testing.T) {
	w := newWorld(t)
	w.app("shop", replaced(t, appYAML, "install:", "ready: [sts/db]\ninstall:"))
	w.c.ready = 50 * time.Millisecond
	text, ok := w.run(t.Context())
	if ok {
		t.Error("the run is good")
	}
	w.wants(text, "install: the app is not ready: not after 50ms", "shop/sts/db is not there", "- smoke: FAILED")
}

func TestOutageNeedsAWorkingApp(t *testing.T) {
	w := newWorld(t)
	w.c.ready, w.deaf = 50*time.Millisecond, "edge2"
	text, ok := w.run(t.Context(), "-link", "link", "-ways", "smoke,outage")
	if ok || slices.Contains(w.done, "cut") {
		t.Errorf("good: %t, did %v", ok, w.done)
	}
	w.wants(text, "- smoke: the app does not answer the client on edge2", "- outage: not started, as the app does not work online")
}

func TestStaysWithAnotherNamespace(t *testing.T) {
	w := newWorld(t)
	w.api.Put(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}})
	before := w.state()
	a, err := loadApp(filepath.Join(w.corpus, "shop"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.c.runApps(t.Context(), []*app{a}, w.options(), io.Discard); err == nil || !strings.Contains(err.Error(), "the namespace shop is there already") {
		t.Errorf("error %v", err)
	}
	w.same(before)
}

func TestKubeconfig(t *testing.T) {
	if _, err := writeKubeconfig(&rest.Config{Host: "h", BearerTokenFile: "/nowhere"}, ""); err == nil {
		t.Error("a token file that is not there is no error")
	}
	file, err := writeKubeconfig(&rest.Config{Host: "https://h", BearerToken: "secret"}, "shop")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Dir(file))
	if st, err := os.Stat(filepath.Dir(file)); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("mode %v, %v", st, err)
	}
	if data, _ := os.ReadFile(file); !strings.Contains(string(data), "token: secret") || !strings.Contains(string(data), "namespace: shop") {
		t.Errorf("it is %s", data)
	}
}

func TestFinalizersOfAGoneOperator(t *testing.T) {
	w := newWorld(t)
	w.api.Put(&edgev1.Site{ObjectMeta: metav1.ObjectMeta{Name: "s", Finalizers: []string{"example.org/operator"}}})
	crd := found{GroupVersionResource: target.CRDs}
	crd.Object = map[string]any{"spec": map[string]any{"group": edgev1.GroupName, "names": map[string]any{"plural": "sites"},
		"versions": []any{map[string]any{"name": "v0", "served": false}, map[string]any{"name": edgev1.SchemeGroupVersion.Version, "served": true}}}}
	sites := edgev1.SchemeGroupVersion.WithResource("sites")
	if err := w.c.dropFinalizers(t.Context(), []found{crd}); err != nil {
		t.Fatal(err)
	}
	if l := apitest.List[edgev1.Site](w.api, sites); len(l) != 1 || len(l[0].Finalizers) > 0 {
		t.Errorf("sites %v", l)
	}
	if err := w.c.deleteCustom(t.Context(), []found{crd}); err != nil {
		t.Fatal(err)
	}
	if l := apitest.List[edgev1.Site](w.api, sites); len(l) > 0 {
		t.Errorf("sites %v", l)
	}
}
