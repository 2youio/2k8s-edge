package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

var (
	epoch       = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	oldVersions = edgev1.Versions{Kubelet: "v1.33.0", KubeAPI: "0.8.0"}
	newVersions = edgev1.Versions{Kubelet: "v1.34.2", KubeAPI: "0.9.0"}
	newTarget   = edgev1.Target{Upgrade: "u1", Build: "2027.01", Versions: newVersions}
)

// host is a fake edge node: a build store, systemd and the processes it runs.
type host struct {
	t   *testing.T
	dir string
	c   client.WithWatch
	clk *clocktesting.FakeClock

	content  map[Artifact]string // what Fetch returns; default "<component> <version>"
	fetchErr error
	fetched  []Artifact
	fetcher  Fetcher
	onFetch  func()

	bad         map[string]bool // versions, or strings in the kubelet's config, that are never healthy
	crash       bool            // systemd gives up on what is not healthy
	kubelet     string          // the running kubelet's version
	config      string          // the config the running kubelet read
	env         string
	restarts    []string
	restart     error // returned by Restart
	restartSoon error // returned by RestartSoon
	timer       []string
	timerAt     time.Time
	units       string            // the directory of the units; "" for none
	loaded      map[string]string // what systemd has read of them
	running     map[string]string // the units that the running processes were started with
	reload      error             // returned by Reload
	runAfter    error             // returned by RunAfter
	wantSelf    bool              // a restart of the agent was asked for

	startContainerd func() error
}

func (h *host) Digest(_ context.Context, build string, a Artifact) (string, error) {
	if h.fetchErr != nil {
		return "", h.fetchErr
	}
	if build != "2027.01" {
		return "", fmt.Errorf("no build %s", build)
	}
	return sum([]byte(artifact(a))), nil
}

// artifact is what a build has for a component.
func artifact(a Artifact) string {
	if a.Component != Containerd {
		return string(a.Component) + " " + a.Version
	}
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	w := tar.NewWriter(z)
	for _, name := range []string{"containerd", "containerd-stress", "ctr", "containerd-shim-runc-v2"} {
		content := name + " " + a.Version
		_ = w.WriteHeader(&tar.Header{Name: "bin/" + name, Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(content))})
		_, _ = w.Write([]byte(content))
	}
	_, _ = w.Close(), z.Close()
	return b.String()
}

func (h *host) Fetch(_ context.Context, a Artifact) (io.ReadCloser, error) {
	h.fetched = append(h.fetched, a)
	if h.onFetch != nil {
		h.onFetch()
	}
	s, ok := h.content[a]
	if !ok {
		s = artifact(a)
	}
	return io.NopCloser(bytes.NewBufferString(s)), nil
}

func (h *host) Restart(_ context.Context, unit string) error {
	h.restarts = append(h.restarts, unit)
	if h.restart != nil {
		return h.restart
	}
	if unit == containerdUnit {
		return h.startContainerd()
	}
	h.kubelet = h.linked(Kubelet)
	h.running[unit] = h.loaded[unit]
	h.config, h.env = h.read(configFile), h.read(envFile)
	return nil
}

func (h *host) RestartSoon(_ context.Context, unit string) error {
	h.restarts = append(h.restarts, unit)
	h.wantSelf = h.restartSoon == nil
	return h.restartSoon
}

func (h *host) Reload(context.Context) error {
	h.restarts = append(h.restarts, "reload")
	if h.reload != nil {
		return h.reload
	}
	files, _ := filepath.Glob(filepath.Join(h.units, "*.service"))
	h.loaded = map[string]string{}
	for _, f := range files {
		b, _ := os.ReadFile(f)
		h.loaded[filepath.Base(f)] = string(b)
	}
	return nil
}

func (h *host) Failed(_ context.Context, unit string) (bool, error) {
	return h.crash && h.Healthy(context.Background(), Kubelet) != nil, nil
}

func (h *host) RunAfter(_ context.Context, _ string, after time.Duration, argv ...string) error {
	if h.runAfter != nil {
		return h.runAfter
	}
	h.timer, h.timerAt = argv, h.clk.Now().Add(after)
	return nil
}

func (h *host) Cancel(context.Context, string) error { h.timer = nil; return nil }

func (h *host) Healthy(_ context.Context, c Component) error {
	v := h.kubelet
	if c == KubeAPI {
		v = h.linked(KubeAPI)
	}
	if h.bad[v] {
		return errors.New("connection refused")
	}
	for s := range h.bad {
		if strings.Contains(h.running[unit(c)], s) {
			return errors.New("bad unit")
		}
		if c == Kubelet && strings.Contains(h.config, s) {
			return errors.New("bad config")
		}
	}
	return nil
}

func (h *host) linked(c Component) string {
	h.t.Helper()
	t, err := os.Readlink(filepath.Join(h.dir, "bin", string(c)))
	if err != nil {
		h.t.Fatal(err)
	}
	return strings.TrimPrefix(t, string(c)+"-")
}

// read returns a file of the current kubelet config.
func (h *host) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(h.dir, "etc", string(KubeletConfig), name))
	return string(b)
}

func (h *host) install(c Component, version string) {
	h.t.Helper()
	path := filepath.Join(h.dir, "bin", string(c))
	_ = os.Remove(path)
	if err := os.WriteFile(path+"-"+version, []byte(string(c)+" "+version), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.Symlink(string(c)+"-"+version, path); err != nil {
		h.t.Fatal(err)
	}
}

// put lays down a binary without linking it.
func (h *host) put(a Artifact, b []byte) {
	h.t.Helper()
	if err := os.WriteFile(h.agent().path(a.Component, a.Version), b, 0o755); err != nil {
		h.t.Fatal(err)
	}
}

// agent starts 2k8s-kube-api from the linked binary, as systemd does.
func (h *host) agent() *Agent {
	if h.wantSelf {
		h.running[unit(KubeAPI)] = h.loaded[unit(KubeAPI)]
	}
	h.wantSelf = false
	return &Agent{Client: h.c, NodeName: "edge-1", Version: h.linked(KubeAPI), Dir: h.dir, Fetcher: h.fetcher, Systemd: h,
		Health: h, Clock: h.clk, HealthTimeout: DefaultHealthTimeout, HealthPoll: DefaultHealthPoll,
		FetchTimeout: DefaultFetchTimeout, Interval: DefaultInterval}
}

// pass reconciles, restarting the agent as often as it asks for.
func (h *host) pass() {
	h.t.Helper()
	for range 4 {
		if err := h.agent().Reconcile(h.t.Context()); err != nil {
			h.t.Fatal(err)
		}
		if !h.wantSelf {
			return
		}
	}
	h.t.Fatal("the agent keeps restarting itself")
}

func newHost(t *testing.T, target *edgev1.Target, objs ...client.Object) *host {
	t.Helper()
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge-1", Labels: map[string]string{edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge}, Annotations: map[string]string{}},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	if target != nil {
		n.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(*target)
	}
	h := &host{t: t, dir: t.TempDir(), clk: clocktesting.NewFakeClock(epoch), content: map[Artifact]string{},
		bad: map[string]bool{}, loaded: map[string]string{}, running: map[string]string{}, kubelet: oldVersions.Kubelet,
		c: fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(append(objs, n)...).Build()}
	h.fetcher = h
	if err := os.Mkdir(filepath.Join(h.dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.install(Kubelet, oldVersions.Kubelet)
	h.install(KubeAPI, oldVersions.KubeAPI)
	return h
}

func (h *host) node() *corev1.Node {
	h.t.Helper()
	var n corev1.Node
	if err := h.c.Get(context.Background(), client.ObjectKey{Name: "edge-1"}, &n); err != nil {
		h.t.Fatal(err)
	}
	return &n
}

func (h *host) setNode(f func(*corev1.Node)) {
	h.t.Helper()
	n := h.node()
	if n.Labels == nil {
		n.Labels = map[string]string{}
	}
	if n.Annotations == nil {
		n.Annotations = map[string]string{}
	}
	f(n)
	if err := h.c.Update(context.Background(), n); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) want(versions edgev1.Versions, status corev1.ConditionStatus, reason, msg string) {
	h.t.Helper()
	n := h.node()
	if got, _ := decode[edgev1.Versions](n, edgev1.AnnotationVersion); got != versions {
		h.t.Errorf("reported %+v, want %+v", got, versions)
	}
	if h.kubelet != versions.Kubelet || h.linked(Kubelet) != versions.Kubelet || h.linked(KubeAPI) != versions.KubeAPI {
		h.t.Errorf("runs kubelet %s, linked %s and %s, want %+v", h.kubelet, h.linked(Kubelet), h.linked(KubeAPI), versions)
	}
	c := nodes.Condition(n, edgev1.ConditionEdgeSoftwareCurrent)
	if c == nil || c.Status != status || c.Reason != reason || !strings.Contains(c.Message, msg) {
		h.t.Errorf("condition %+v, want %s %s %q", c, status, reason, msg)
	}
	if !nodes.IsReady(n) {
		h.t.Error("the kubelet's own condition was lost")
	}
}

func (h *host) failedTarget() string { return h.node().Annotations[edgev1.AnnotationFailedTarget] }

func TestReportsWithoutATarget(t *testing.T) {
	h := newHost(t, nil)
	h.pass()
	h.want(oldVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
	if len(h.restarts) != 0 {
		t.Fatalf("restarts %v", h.restarts)
	}
	rv := h.node().ResourceVersion
	h.clk.Step(time.Hour)
	h.pass()
	if h.node().ResourceVersion != rv {
		t.Fatal("wrote the Node with nothing to say")
	}
}

func TestUpgrade(t *testing.T) {
	h := newHost(t, &newTarget)
	h.install(Kubelet, "v1.32.0") // an older leftover
	h.install(Kubelet, oldVersions.Kubelet)
	h.pass()
	h.want(newVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
	if strings.Join(h.restarts, ",") != "kubelet.service,2k8s-kube-api.service" || len(h.fetched) != 2 {
		t.Fatalf("restarts %v, fetched %v", h.restarts, h.fetched)
	}
	if h.timer != nil || h.failedTarget() != "" {
		t.Fatal("rollback timer or failure left")
	}
	files, _ := filepath.Glob(filepath.Join(h.dir, "bin", "kubelet-*"))
	if len(files) != 2 {
		t.Fatalf("binaries %v, want the new and the previous", files)
	}
	h.pass()
	if len(h.restarts) != 2 {
		t.Fatal("restarted again at the target")
	}
}

func TestOnlyWhatChangedIsInstalled(t *testing.T) {
	h := newHost(t, &edgev1.Target{Build: "2027.01", Versions: edgev1.Versions{Kubelet: oldVersions.Kubelet, KubeAPI: "0.9.0"}})
	h.pass()
	h.want(edgev1.Versions{Kubelet: oldVersions.Kubelet, KubeAPI: "0.9.0"}, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
	if strings.Join(h.restarts, ",") != "2k8s-kube-api.service" {
		t.Fatalf("restarts %v", h.restarts)
	}
}

func TestBadDigestInstallsNothing(t *testing.T) {
	h := newHost(t, &newTarget)
	h.content[Artifact{KubeAPI, "0.9.0"}] = "tampered" // the kubelet's is good, and still not installed
	h.pass()
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonDigestMismatch, "2k8s-kube-api 0.9.0: sha256 is")
	if len(h.restarts) != 0 || h.failedTarget() != nodes.Encode(newTarget) {
		t.Fatalf("restarts %v, failed target %q", h.restarts, h.failedTarget())
	}
	if _, err := os.Stat(filepath.Join(h.dir, "bin", "2k8s-kube-api-0.9.0")); err == nil {
		t.Fatal("the bad binary was kept")
	}
	n := len(h.fetched)
	h.pass()
	if len(h.fetched) != n {
		t.Fatal("a failed target was fetched again")
	}
}

func TestTargetChangedDuringTheDownload(t *testing.T) {
	h := newHost(t, &newTarget)
	h.onFetch = func() {
		h.setNode(func(n *corev1.Node) {
			n.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(edgev1.Target{Versions: oldVersions})
		})
	}
	h.pass()
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonInstalling, "changed during the download")
	h.pass()
	h.want(oldVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
	if len(h.restarts) != 0 {
		t.Fatalf("restarts %v", h.restarts)
	}
}

func TestTargetUnreadableAfterTheDownload(t *testing.T) {
	h := newHost(t, &newTarget)
	a := h.agent()
	gets := 0
	a.Client = interceptor.NewClient(h.c, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
		if _, ok := o.(*corev1.Node); ok {
			if gets++; gets == 2 {
				return errors.New("tunnel down")
			}
		}
		return c.Get(ctx, k, o, opts...)
	}})
	if err := a.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonInstalling, "tunnel down")
	h.pass()
	h.want(newVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
}

func TestKubeletRollback(t *testing.T) {
	for _, crash := range []bool{false, true} {
		h := newHost(t, &newTarget)
		h.bad[newVersions.Kubelet], h.crash = true, crash
		h.pass()
		h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonRolledBack, "kubelet v1.34.2: ")
		took := h.clk.Since(epoch)
		if crash && took != 0 {
			t.Errorf("a failed unit was waited for: %s", took)
		}
		if !crash && (took < 5*time.Minute || took > 5*time.Minute+DefaultHealthPoll) {
			t.Errorf("rolled back after %s", took)
		}
		if h.failedTarget() != nodes.Encode(newTarget) || strings.Join(h.restarts, ",") != "kubelet.service,kubelet.service" {
			t.Errorf("failed target %q, restarts %v", h.failedTarget(), h.restarts)
		}
		h.pass()
		if len(h.restarts) != 2 {
			t.Error("a failed target was tried again")
		}

		// The hub reverts the target: the reason stays. A new upgrade tries again.
		h.setNode(func(n *corev1.Node) {
			n.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(edgev1.Target{Build: "2026.12", Versions: oldVersions})
		})
		h.pass()
		h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonRolledBack, "")
		delete(h.bad, newVersions.Kubelet)
		h.setNode(func(n *corev1.Node) {
			second := newTarget
			second.Upgrade = "u2"
			n.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(second)
		})
		h.pass()
		h.want(newVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
		if h.failedTarget() != "" {
			t.Error("the failure outlived the next attempt")
		}
	}
}

func TestRestartErrorRollsBack(t *testing.T) {
	h := newHost(t, &newTarget)
	h.restart = errors.New("job failed")
	h.pass()
	if h.linked(Kubelet) != oldVersions.Kubelet || h.failedTarget() == "" {
		t.Fatal("not rolled back")
	}
	c := nodes.Condition(h.node(), edgev1.ConditionEdgeSoftwareCurrent)
	if !strings.Contains(c.Message, "job failed; the previous kubelet was restored, and is not healthy either: job failed") {
		t.Fatalf("message %q", c.Message)
	}
}

func TestSelfRollbackByTheNewAgent(t *testing.T) {
	h := newHost(t, &newTarget)
	h.bad[newVersions.KubeAPI] = true
	h.pass()
	// The target is installed whole or not at all: the kubelet goes back too.
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonRolledBack, "2k8s-kube-api 0.9.0: not healthy within 4m30s: connection refused")
	if h.failedTarget() != nodes.Encode(newTarget) {
		t.Fatal("failure not reported")
	}
	if files, _ := filepath.Glob(filepath.Join(h.dir, "bin", "*-*")); len(files) != 3 { // 2k8s-kube-api has one itself
		t.Fatalf("binaries %v, want the link and the old ones only", files)
	}
}

func TestFetchErrorIsRetried(t *testing.T) {
	h := newHost(t, &newTarget, configMap("10.0.0.10", "maxPods: 50\n"))
	h.fetchErr = errors.New("no releases")
	h.pass()
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonFetchFailed, "kubelet v1.34.2: no releases")
	if !strings.Contains(h.config, "maxPods: 50") {
		t.Fatalf("kubelet config not applied: %q", h.config)
	}
	h.put(Artifact{Kubelet, newVersions.Kubelet}, nil) // by hand
	h.pass()
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonFetchFailed, "2k8s-kube-api 0.9.0: no releases")
	if h.failedTarget() != "" {
		t.Fatal("a fetch error is not a failed target")
	}
	h.fetchErr = nil
	h.pass()
	h.want(newVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
}

func TestSelfRollbackByTheTimer(t *testing.T) {
	h := newHost(t, &newTarget)
	old := h.agent()
	if err := old.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !h.wantSelf || h.linked(KubeAPI) != newVersions.KubeAPI {
		t.Fatal("no restart into the new agent")
	}
	if err := old.Reconcile(t.Context()); err != nil || h.linked(KubeAPI) != newVersions.KubeAPI {
		t.Fatal("the old process undid its own restart")
	}
	argv := []string{filepath.Join(h.dir, "bin", "2k8s-kube-api-0.8.0"), RollbackCommand, "-" + DirFlag, h.dir}
	if !slices.Equal(h.timer, argv) || h.timerAt.Sub(h.clk.Now()) != 5*time.Minute {
		t.Fatalf("timer %v at %v", h.timer, h.timerAt)
	}
	// The new binary crashes at its start; the timer runs the old one's rollback.
	h.wantSelf = false
	if err := old.RollbackSelf(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !h.wantSelf || h.linked(KubeAPI) != oldVersions.KubeAPI {
		t.Fatal("not rolled back")
	}
	h.pass()
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonRolledBack, "the previous 2k8s-kube-api was restored")
	h.wantSelf = false
	if err := old.RollbackSelf(t.Context()); err != nil || h.wantSelf {
		t.Fatal("a late timer must do nothing")
	}
}

func TestSelfSwitchInterruptedBeforeTheRestart(t *testing.T) {
	h := newHost(t, &newTarget)
	if err := h.agent().Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The old version starts again, not rolled back: it makes the switch again.
	a := h.agent()
	a.Version = oldVersions.KubeAPI
	if err := a.Reconcile(t.Context()); err != nil || !h.wantSelf {
		t.Fatalf("switch not made again: %v", err)
	}
	h.pass()
	h.want(newVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
	if len(h.fetched) != 2 {
		t.Fatalf("fetched again: %v", h.fetched)
	}
}

func TestNoBinaryToRollBackTo(t *testing.T) {
	h := newHost(t, &newTarget)
	if err := os.Remove(filepath.Join(h.dir, "bin", "2k8s-kube-api-0.8.0")); err != nil {
		t.Fatal(err)
	}
	h.pass()
	c := nodes.Condition(h.node(), edgev1.ConditionEdgeSoftwareCurrent)
	if h.linked(KubeAPI) != "0.8.0" || c.Reason != edgev1.ReasonInstallFailed || !strings.Contains(c.Message, "no binary to roll back to") {
		t.Fatalf("condition %+v", c)
	}
}

func TestKubeletSwitchInterrupted(t *testing.T) {
	// The agent stops while it waits for the new kubelet; the next one finishes, offline too.
	h := newHost(t, &newTarget)
	h.bad[newVersions.Kubelet] = true
	ctx, cancel := context.WithCancel(t.Context())
	a := h.agent()
	a.Health = healthFunc(func() error { cancel(); return errors.New("starting") })
	if err := a.Reconcile(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("error %v", err)
	}
	if h.linked(Kubelet) != newVersions.Kubelet {
		t.Fatal("rolled back because the agent stopped")
	}
	b := h.agent()
	b.Client = interceptor.NewClient(h.c, interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return errors.New("offline")
	}})
	if err := b.Reconcile(t.Context()); err == nil || h.kubelet != oldVersions.Kubelet {
		t.Fatalf("a bad kubelet must be rolled back without the tunnel: %v", err)
	}
	h.pass()
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonRolledBack, "")
}

type healthFunc func() error

func (f healthFunc) Healthy(context.Context, Component) error { return f() }

func TestFailureClearedByAnUpgradeToWhatRuns(t *testing.T) {
	h := newHost(t, &newTarget)
	h.bad[newVersions.Kubelet] = true
	h.pass()
	h.setNode(func(n *corev1.Node) {
		n.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(edgev1.Target{Upgrade: "u2", Build: "2026.12", Versions: oldVersions})
	})
	h.pass()
	h.want(oldVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
}

func TestSelfRollbackRestartIsAskedForAgain(t *testing.T) {
	h := newHost(t, &newTarget)
	h.bad[newVersions.KubeAPI] = true
	if err := h.agent().Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.restartSoon = errors.New("bus down")
	a := h.agent()
	if err := a.Reconcile(t.Context()); err == nil || h.linked(KubeAPI) != oldVersions.KubeAPI {
		t.Fatalf("want an error after the link: %v", err)
	}
	h.restartSoon = nil
	if err := a.Reconcile(t.Context()); err != nil || !h.wantSelf {
		t.Fatalf("no restart into the previous agent: %v", err)
	}
	h.pass()
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonRolledBack, "2k8s-kube-api 0.9.0")
}

func TestSwitchErrorIsUndoneFirst(t *testing.T) {
	// The restart into the new agent fails: a config change must wait for the pass that undoes it.
	h := newHost(t, &newTarget, configMap("10.4.0.1", ""))
	h.restartSoon = errors.New("bus down")
	h.pass()
	c := nodes.Condition(h.node(), edgev1.ConditionEdgeSoftwareCurrent)
	if c.Reason != edgev1.ReasonInstallFailed || h.config != "" {
		t.Fatalf("condition %+v, config %q", c, h.config)
	}
	h.restartSoon = nil
	a := h.agent()
	a.Version = oldVersions.KubeAPI // the old process still runs
	if err := a.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.pass()
	h.want(newVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
}

func TestBadTargets(t *testing.T) {
	for _, target := range []string{"{", `{"kubelet":"../../etc/x","kubeApi":"1"}`, `{"kubelet":"v1"}`} {
		h := newHost(t, nil)
		h.setNode(func(n *corev1.Node) { n.Annotations[edgev1.AnnotationTargetVersion] = target })
		h.pass()
		h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonInstallFailed, "target version")
	}
}

func TestUnversionedLayout(t *testing.T) {
	h := newHost(t, &newTarget)
	link := filepath.Join(h.dir, "bin", "kubelet")
	if err := errors.Join(os.Remove(link), os.Symlink("/usr/bin/kubelet", link)); err != nil {
		t.Fatal(err)
	}
	a := h.agent()
	if err := a.Reconcile(t.Context()); err == nil {
		t.Fatal("no error")
	}
	if c := nodes.Condition(h.node(), edgev1.ConditionEdgeSoftwareCurrent); c == nil || c.Reason != edgev1.ReasonInstallFailed {
		t.Fatalf("condition %+v", c)
	}
}

func TestCorruptState(t *testing.T) {
	h := newHost(t, nil)
	if err := os.WriteFile(filepath.Join(h.dir, "agent-state.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.agent().Reconcile(t.Context()); err == nil {
		t.Fatal("no error")
	}
	c := nodes.Condition(h.node(), edgev1.ConditionEdgeSoftwareCurrent)
	if c == nil || c.Reason != edgev1.ReasonInstallFailed || !strings.Contains(c.Message, "agent-state.json") {
		t.Fatalf("condition %+v", c)
	}
}

func TestRun(t *testing.T) {
	h := newHost(t, nil)
	left := tunneltest.Write(t, filepath.Join(h.dir, "bin"), ".tmp-1", []byte("half a download"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	wake := make(chan struct{})
	done := make(chan error)
	go func() { done <- h.agent().Run(ctx, wake) }()
	wake <- struct{}{} // taken only after the first pass
	tunneltest.Eventually(t, h.clk.HasWaiters)
	h.clk.Step(2 * DefaultInterval) // more than its jitter
	wake <- struct{}{}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := os.Stat(left); err == nil {
		t.Error("the leftover of a killed process stays")
	}
	h.want(oldVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
}

func TestVersionNotReportedWhileASwitchIsPending(t *testing.T) {
	h := newHost(t, nil)
	h.pass()
	h.install(Kubelet, newVersions.Kubelet) // linked, but the kubelet was not restarted
	st := &state{Pending: &pending{Component: Kubelet, Previous: oldVersions.Kubelet}}
	if err := h.agent().report(t.Context(), h.node(), st, "", &verdict{edgev1.ReasonInstallFailed, "I/O error"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := decode[edgev1.Versions](h.node(), edgev1.AnnotationVersion); got != oldVersions {
		t.Fatalf("reported %+v", got)
	}
}

func TestRevertWithoutTheOldBuild(t *testing.T) {
	// The kubelet was switched, the agent was not; the hub then asks for the old versions.
	h := newHost(t, &newTarget)
	h.restartSoon = errors.New("bus down")
	h.pass()
	h.restartSoon = nil
	h.setNode(func(n *corev1.Node) {
		n.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(edgev1.Target{Versions: oldVersions})
	})
	a := h.agent()
	a.Version = oldVersions.KubeAPI // the old process still runs
	if err := a.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.want(oldVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
}

func TestKubeletRestoreInterrupted(t *testing.T) {
	// The new agent was rolled back; its previous one stops while it puts the kubelet back.
	h := newHost(t, &newTarget)
	h.bad[newVersions.KubeAPI] = true
	for range 2 { // into the new agent, then back
		if err := h.agent().Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	h.restart = context.Canceled // exec refuses a cancelled context
	if err := h.agent().Reconcile(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("error %v", err)
	}
	if h.linked(Kubelet) != oldVersions.Kubelet || h.kubelet != newVersions.Kubelet {
		t.Fatalf("setup: linked %s, runs %s", h.linked(Kubelet), h.kubelet)
	}
	h.restart = nil
	h.setNode(func(n *corev1.Node) { // meanwhile the hub has reverted the target
		n.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(edgev1.Target{Build: "2026.12", Versions: oldVersions})
	})
	h.pass()
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonRolledBack, "the previous kubelet is restored")
	if files, _ := filepath.Glob(filepath.Join(h.dir, "bin", "kubelet-*")); len(files) != 1 {
		t.Fatalf("kubelets %v", files)
	}
}

// decode reads a JSON annotation; ok is false when it is missing or malformed.
func decode[T any](n *corev1.Node, key string) (v T, ok bool) {
	return v, json.Unmarshal([]byte(n.Annotations[key]), &v) == nil
}
