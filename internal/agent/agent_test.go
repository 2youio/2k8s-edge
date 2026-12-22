package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
)

var (
	epoch       = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	oldVersions = edgev1.Versions{Kubelet: "v1.33.0", KubeAPI: "0.8.0"}
	newVersions = edgev1.Versions{Kubelet: "v1.34.2", KubeAPI: "0.9.0"}
	newTarget   = edgev1.Target{Build: "2027.01", Versions: newVersions}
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

	bad      map[string]bool // versions, or strings in the kubelet's config, that are never healthy
	crash    bool            // systemd gives up on what is not healthy
	kubelet  string          // the running kubelet's version
	config   string          // the config the running kubelet read
	env      string
	restarts []string
	restart  error // returned by Restart
	timer    []string
	timerAt  time.Time
	wantSelf bool // a restart of the agent was asked for
}

func (h *host) Digest(_ context.Context, build string, a Artifact) (string, error) {
	if h.fetchErr != nil {
		return "", h.fetchErr
	}
	if build != "2027.01" {
		return "", fmt.Errorf("no build %s", build)
	}
	sum := sha256.Sum256([]byte(string(a.Component) + " " + a.Version))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func (h *host) Fetch(_ context.Context, _ string, a Artifact) (io.ReadCloser, error) {
	h.fetched = append(h.fetched, a)
	s, ok := h.content[a]
	if !ok {
		s = string(a.Component) + " " + a.Version
	}
	return io.NopCloser(bytes.NewBufferString(s)), nil
}

func (h *host) Restart(_ context.Context, unit string) error {
	h.restarts = append(h.restarts, unit)
	if h.restart != nil {
		return h.restart
	}
	h.kubelet = h.linked(Kubelet)
	h.config, h.env = h.read(kubeletConfigFile), h.read(kubeletEnvFile)
	return nil
}

func (h *host) RestartSoon(_ context.Context, unit string) error {
	h.restarts = append(h.restarts, unit)
	h.wantSelf = true
	return nil
}

func (h *host) Failed(_ context.Context, unit string) (bool, error) {
	return h.crash && h.Healthy(context.Background(), Kubelet) != nil, nil
}

func (h *host) RunAfter(_ context.Context, _ string, after time.Duration, argv ...string) error {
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

func (h *host) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(h.dir, name))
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

// agent starts 2k8s-kube-api from the linked binary, as systemd does.
func (h *host) agent() *Agent {
	h.wantSelf = false
	return &Agent{Client: h.c, NodeName: "edge-1", Version: h.linked(KubeAPI), Dir: h.dir, Fetcher: h, Systemd: h,
		Health: h, Clock: h.clk, HealthTimeout: DefaultHealthTimeout, HealthPoll: DefaultHealthPoll, Interval: DefaultInterval}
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
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge-1", Labels: map[string]string{}, Annotations: map[string]string{}},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	if target != nil {
		n.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(*target)
	}
	h := &host{t: t, dir: t.TempDir(), clk: clocktesting.NewFakeClock(epoch), content: map[Artifact]string{},
		bad: map[string]bool{}, kubelet: oldVersions.Kubelet,
		c: fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(append(objs, n)...).Build()}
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
	if got, _ := nodes.Reported(n); got != versions {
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

func TestFetchErrorIsRetried(t *testing.T) {
	h := newHost(t, &newTarget)
	h.fetchErr = errors.New("tunnel down")
	h.pass()
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonFetchFailed, "tunnel down")
	if h.failedTarget() != "" {
		t.Fatal("a fetch error is not a failed target")
	}
	h.fetchErr = nil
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
			n.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(newTarget)
			delete(n.Annotations, edgev1.AnnotationFailedTarget)
		})
		h.pass()
		h.want(newVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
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
	if !strings.Contains(c.Message, "job failed; v1.33.0 was restored; kubelet v1.33.0 is not healthy either: job failed") {
		t.Fatalf("message %q", c.Message)
	}
}

func TestSelfRollbackByTheNewAgent(t *testing.T) {
	h := newHost(t, &newTarget)
	h.bad[newVersions.KubeAPI] = true
	h.pass()
	// The target is installed whole or not at all: the kubelet goes back too.
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonRolledBack, "2k8s-kube-api 0.9.0: not healthy within 5m0s")
	if h.failedTarget() != nodes.Encode(newTarget) {
		t.Fatal("failure not reported")
	}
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
	if len(h.timer) != 2 || h.timer[0] != filepath.Join(h.dir, "bin", "2k8s-kube-api-0.8.0") || h.timer[1] != RollbackCommand ||
		h.timerAt.Sub(h.clk.Now()) != 5*time.Minute {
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
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonRolledBack, "0.8.0 was restored")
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

func TestFailureOfAnOldTargetIsDropped(t *testing.T) {
	h := newHost(t, &newTarget)
	a := h.agent()
	if err := a.saveState(&state{Failure: &failure{Target: edgev1.Target{Build: "x", Versions: newVersions}}}); err != nil {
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
}

func TestRun(t *testing.T) {
	h := newHost(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	wake := make(chan struct{})
	done := make(chan error)
	go func() { done <- h.agent().Run(ctx, wake) }()
	wake <- struct{}{} // taken only after the first pass
	for !h.clk.HasWaiters() {
		time.Sleep(time.Millisecond)
	}
	h.clk.Step(DefaultInterval)
	wake <- struct{}{}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	h.want(oldVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
}
