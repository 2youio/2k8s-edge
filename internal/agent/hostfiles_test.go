package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	corev1 "k8s.io/api/core/v1"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

const failedUnit = "2k8s-kube-api-failed.service"

// release is the files of a 2k8s-kube-api version: each unit says of which.
func release(version string) fstest.MapFS {
	files := fstest.MapFS{"join.sh": {Data: []byte("join " + version)}, "kubelet-config.yaml": {Data: []byte("kind: KubeletConfiguration")}}
	for _, u := range []string{unit(Kubelet), unit(KubeAPI), failedUnit} {
		files[u] = &fstest.MapFile{Data: []byte(u + " of " + version)}
	}
	return files
}

// unitHost is a host with the units of the old release, whose binary knows nothing of them, as that
// of the first release.
type unitHost struct {
	*host
	files     map[string]fs.FS // by version
	switching string
}

func newUnitHost(t *testing.T, target *edgev1.Target) *unitHost {
	h := &unitHost{host: newHost(t, target), files: map[string]fs.FS{newVersions.KubeAPI: release(newVersions.KubeAPI)}}
	h.units = t.TempDir()
	for name, f := range release(oldVersions.KubeAPI) {
		if strings.HasSuffix(name, ".service") {
			h.setUnit(name, string(f.Data))
		}
	}
	if err := h.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.running, h.restarts = map[string]string{unit(Kubelet): h.loaded[unit(Kubelet)], unit(KubeAPI): h.loaded[unit(KubeAPI)]}, nil
	return h
}

func (h *unitHost) setUnit(name, content string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.units, name), []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *unitHost) agent() *Agent {
	a := h.host.agent()
	a.Files, a.UnitsDir, a.Switching = h.files[a.Version], h.units, h.switching
	return a
}

// starts reports whether 2k8s-kube-api starts with the unit that systemd has.
func (h *unitHost) starts() bool { return !strings.Contains(h.loaded[unit(KubeAPI)], "no start") }

// settle runs the agent until it wants no restart. One that does not start is undone by the timer.
func (h *unitHost) settle() {
	h.t.Helper()
	for range 8 {
		if h.starts() {
			if err := h.agent().Reconcile(h.t.Context()); err != nil {
				h.t.Fatal(err)
			}
		} else if h.timer == nil {
			h.t.Fatal("2k8s-kube-api does not start, and nothing undoes that")
		} else {
			version := strings.TrimPrefix(filepath.Base(h.timer[0]), "2k8s-kube-api-")
			a := &Agent{Version: version, Dir: h.dir, Systemd: h, Clock: h.clk, HealthTimeout: DefaultHealthTimeout, Files: h.files[version], UnitsDir: h.units}
			if err := a.RollbackSelf(h.t.Context()); err != nil {
				h.t.Fatal(err)
			}
		}
		if !h.wantSelf {
			return
		}
	}
	h.t.Fatal("the agent keeps restarting itself")
}

// runs checks that the host has the units of a version, and that what runs was started with them.
func (h *unitHost) runs(version string) {
	h.t.Helper()
	for name, f := range release(version) {
		if !strings.HasSuffix(name, ".service") {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(h.units, name))
		if string(b) != string(f.Data) || h.loaded[name] != string(f.Data) {
			h.t.Errorf("%s is %q, systemd has %q, want %q", name, b, h.loaded[name], f.Data)
		}
		if r, ok := h.running[name]; ok && r != string(f.Data) {
			h.t.Errorf("what runs was started with %q, want %q", r, f.Data)
		}
	}
	if st, err := h.agent().loadState(); err != nil || st.Pending != nil {
		h.t.Errorf("state %+v, %v", st, err)
	}
}

func TestFilesOfARelease(t *testing.T) {
	h := newUnitHost(t, &newTarget)
	h.settle()
	h.want(newVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
	h.runs(newVersions.KubeAPI)
	if got := strings.Join(h.restarts, ","); got != "kubelet.service,2k8s-kube-api.service,reload,kubelet.service,2k8s-kube-api.service" {
		t.Errorf("restarts %s", got)
	}
	if b, err := os.ReadFile(filepath.Join(h.dir, "share", "join.sh")); string(b) != "join 0.9.0" {
		t.Errorf("join.sh %q %v", b, err)
	}
	if st, _ := os.Stat(filepath.Join(h.dir, "share", "join.sh")); st.Mode().Perm() != 0o755 {
		t.Errorf("join.sh has mode %s", st.Mode())
	}
	n := len(h.restarts)
	h.settle()
	if len(h.restarts) != n || h.timer != nil {
		t.Errorf("not at rest: %v, timer %v", h.restarts[n:], h.timer)
	}
}

// TestOnlyWhatChangedIsRestarted also covers a unit that someone has edited, and one that is new.
func TestOnlyWhatChangedIsRestarted(t *testing.T) {
	for name, want := range map[string]string{failedUnit: "reload", unit(Kubelet): "reload,kubelet.service", unit(KubeAPI): "reload,2k8s-kube-api.service"} {
		h := newUnitHost(t, nil)
		h.files[oldVersions.KubeAPI] = release(oldVersions.KubeAPI)
		h.setUnit(name, "edited")
		if name == failedUnit {
			if err := os.Remove(filepath.Join(h.units, name)); err != nil {
				t.Fatal(err)
			}
		}
		h.settle()
		h.want(oldVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
		if got := strings.Join(h.restarts, ","); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
		h.runs(oldVersions.KubeAPI)
	}
}

// TestBadFilesOfARelease: the node goes back to the binaries and units of before.
func TestBadFilesOfARelease(t *testing.T) {
	for name, content := range map[string]string{unit(Kubelet): "broken", unit(KubeAPI): "broken", unit(KubeAPI) + " ": "no start"} {
		t.Run(name+content, func(t *testing.T) {
			h := newUnitHost(t, &newTarget)
			files := release(newVersions.KubeAPI)
			files[strings.TrimSpace(name)].Data = []byte(content)
			h.files[newVersions.KubeAPI] = files
			h.bad["broken"] = true
			h.settle()
			h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonRolledBack, "2k8s-kube-api 0.9.0: the systemd units of its release do not work: ")
			h.runs(oldVersions.KubeAPI)
			if h.failedTarget() != nodes.Encode(newTarget) {
				t.Errorf("failed target %q", h.failedTarget())
			}
			n := len(h.restarts)
			h.settle()
			if len(h.restarts) != n {
				t.Error("tried again")
			}
		})
	}
}

// TestBadFilesWithoutAnotherRelease: there is nothing but the units to go back to.
func TestBadFilesWithoutAnotherRelease(t *testing.T) {
	for _, name := range []string{unit(Kubelet), unit(KubeAPI)} {
		h := newUnitHost(t, nil)
		files := release(oldVersions.KubeAPI)
		files[name].Data = []byte("broken")
		h.files[oldVersions.KubeAPI], h.bad["broken"] = files, true
		h.settle()
		h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonRolledBack, "the systemd units of its release do not work")
		h.runs(oldVersions.KubeAPI)
		n := len(h.restarts)
		h.settle()
		if len(h.restarts) != n {
			t.Error("tried again")
		}
		h.setUnit(name, "broken") // someone wants it so
		delete(h.bad, "broken")
		h.settle()
		h.want(oldVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
	}
}

// crash is what a power cut ends a process with, in these tests.
type crash struct{}

// TestFilesInterrupted cuts the power, or ends the process, after each write of the state, and before each call of systemd's.
// After the boot 2k8s-kube-api starts, or its OnFailure has each binary roll back, which is cut off too.
func TestFilesInterrupted(t *testing.T) {
	type cut struct {
		unit, content string
		boot          bool // else only the process ends
	}
	var cuts []cut
	for _, boot := range []bool{true, false} {
		cuts = append(cuts, cut{"", "", boot}, cut{unit(Kubelet), "broken", boot}, cut{unit(KubeAPI), "broken", boot}, cut{unit(KubeAPI), "no start", boot})
	}
	for _, bad := range cuts {
		for n := 1; ; n++ {
			h := newUnitHost(t, &newTarget)
			h.bad["broken"] = true
			if bad.unit != "" {
				files := release(newVersions.KubeAPI)
				files[bad.unit].Data = []byte(bad.content)
				h.files[newVersions.KubeAPI] = files
			}
			steps := 0
			step := func() {
				if steps++; steps == n {
					panic(crash{})
				}
			}
			// run reports whether f ended by itself.
			run := func(a *Agent, f func(context.Context) error) (ended bool) {
				a.Systemd, a.saved = cutSystemd{h.host, step}, step
				defer func() {
					if r := recover(); r != nil {
						if r != any(crash{}) {
							panic(r)
						}
						h.wantSelf = true
						if !bad.boot {
							return
						}
						h.timer = nil
						if err := h.Reload(t.Context()); err != nil {
							t.Fatal(err)
						}
						_ = h.Restart(t.Context(), unit(Kubelet))
					}
				}()
				if err := f(t.Context()); err != nil {
					t.Fatalf("%v, step %d: %v", bad, n, err)
				}
				return true
			}
			for range 20 {
				if h.starts() {
					a := h.agent()
					if run(a, a.Reconcile) && !h.wantSelf {
						break
					}
					continue
				}
				for _, v := range []string{oldVersions.KubeAPI, newVersions.KubeAPI} {
					a := h.agent()
					a.Version, a.Health = v, nil
					if !run(a, a.RollbackSelf) {
						break
					}
				}
				h.wantSelf = true
			}
			if bad.unit == "" {
				h.want(newVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
				h.runs(newVersions.KubeAPI)
			} else {
				h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonRolledBack, "")
				h.runs(oldVersions.KubeAPI)
			}
			if h.timer != nil {
				t.Error("the timer is left")
			}
			if t.Failed() {
				t.Fatalf("%v, cut at step %d", bad, n)
			}
			if steps < n {
				if n < 15 {
					t.Fatalf("only %d steps", steps)
				}
				break
			}
		}
	}
}

// cutSystemd calls step before each of systemd's calls that changes something.
type cutSystemd struct {
	*host
	step func()
}

func (s cutSystemd) Restart(ctx context.Context, unit string) error {
	s.step()
	return s.host.Restart(ctx, unit)
}

func (s cutSystemd) RestartSoon(ctx context.Context, unit string) error {
	s.step()
	return s.host.RestartSoon(ctx, unit)
}

func (s cutSystemd) Reload(ctx context.Context) error {
	s.step()
	return s.host.Reload(ctx)
}

func (s cutSystemd) RunAfter(ctx context.Context, name string, after time.Duration, argv ...string) error {
	s.step()
	return s.host.RunAfter(ctx, name, after, argv...)
}

func (s cutSystemd) Cancel(ctx context.Context, name string) error {
	s.step()
	return s.host.Cancel(ctx, name)
}

// TestLateRollback: the timer's process comes when the agent has ended the change, or the other way round.
func TestLateRollback(t *testing.T) {
	h := newUnitHost(t, &newTarget)
	if err := errors.Join(h.agent().Reconcile(t.Context()), h.agent().Reconcile(t.Context())); err != nil {
		t.Fatal(err)
	}
	late, err := h.agent().loadState()
	if err != nil || late.Pending == nil || !late.Pending.Judge {
		t.Fatalf("%+v %v", late, err)
	}
	h.settle()
	n := len(h.restarts)
	if err := h.agent().endFiles(t.Context(), late, giveUp, "late"); err != nil || len(h.restarts) != n {
		t.Fatalf("%v, restarts %v", err, h.restarts[n:])
	}
	h.runs(newVersions.KubeAPI)

	h = newUnitHost(t, &newTarget)
	if err := errors.Join(h.agent().Reconcile(t.Context()), h.agent().Reconcile(t.Context())); err != nil {
		t.Fatal(err)
	}
	a := h.agent()
	a.Health = healthFunc(func() error { // the agent waits while the timer fires
		if err := h.agent().RollbackSelf(t.Context()); err != nil {
			t.Fatal(err)
		}
		return nil
	})
	if err := a.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.wantSelf = true // the rollback has asked for it
	h.settle()
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonRolledBack, "not healthy in time")
	h.runs(oldVersions.KubeAPI)
}

// TestFilesTriedAgain: a broken link looks like a unit that does not work.
func TestFilesTriedAgain(t *testing.T) {
	h := newUnitHost(t, nil)
	files := release(oldVersions.KubeAPI)
	files[unit(KubeAPI)].Data = []byte("other")
	h.files[oldVersions.KubeAPI], h.bad["other"] = files, true
	h.settle()
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonRolledBack, "")
	delete(h.bad, "other")
	h.clk.Step(filesRetry)
	h.settle()
	h.want(oldVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
}

func TestFilesFailureWaits(t *testing.T) {
	now := time.Now()
	f := &filesFailure{Digest: "a", At: now, Retry: time.Hour}
	for _, c := range []struct {
		digest string
		after  time.Duration
		want   bool
	}{{"a", 0, true}, {"a", time.Hour, false}, {"a", -time.Minute, false}, {"b", 0, false}} {
		if got := f.waits(c.digest, now.Add(c.after)); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

// TestRollbackWhileTheKubeletStarts: the timer undoes the units, and the kubelet works with the old one.
func TestRollbackWhileTheKubeletStarts(t *testing.T) {
	h := newUnitHost(t, &newTarget)
	if err := h.agent().Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	a := h.agent()
	health, fired := a.Health, false
	a.Health = componentHealth(func(ctx context.Context, c Component) error {
		if c == Kubelet && !fired {
			fired = true
			if err := h.agent().RollbackSelf(ctx); err != nil {
				t.Fatal(err)
			}
		}
		return health.Healthy(ctx, c)
	})
	if err := a.Reconcile(t.Context()); err != nil || !fired {
		t.Fatal(err, fired)
	}
	h.wantSelf = true // the rollback has asked for it
	h.settle()
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonRolledBack, "not healthy in time")
	h.runs(oldVersions.KubeAPI)
}

type componentHealth func(context.Context, Component) error

func (f componentHealth) Healthy(ctx context.Context, c Component) error { return f(ctx, c) }

// TestUnitsThatEndTheAgent: with them, the restart of the kubelet ends 2k8s-kube-api too.
func TestUnitsThatEndTheAgent(t *testing.T) {
	h := newUnitHost(t, nil)
	h.files[oldVersions.KubeAPI] = release("other")
	ended := 0
	for range 20 {
		ctx, cancel := context.WithCancel(t.Context())
		a := h.agent()
		health := a.Health
		a.Health = componentHealth(func(ctx context.Context, c Component) error {
			if c == Kubelet && h.running[unit(Kubelet)] == unit(Kubelet)+" of other" {
				ended++
				cancel()
				return ctx.Err()
			}
			return health.Healthy(ctx, c)
		})
		_ = a.Reconcile(ctx)
		cancel()
		h.wantSelf = true
	}
	if ended != maxUndone {
		t.Errorf("tried %d times", ended)
	}
	h.settle()
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonRolledBack, "ended each time")
	h.runs(oldVersions.KubeAPI)
}

// TestLockEnds: systemd may wait for the agent to end while a rollback holds the lock.
func TestLockEnds(t *testing.T) {
	a := newUnitHost(t, nil).agent()
	unlock, err := a.lockState(t.Context(), &state{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := a.lockState(ctx, &state{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error %v", err)
	}
	unlock()
	unlock, err = a.lockState(t.Context(), &state{})
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}

// TestFilesDuringAConversion: convert.sh looks whether the units keep running.
func TestFilesDuringAConversion(t *testing.T) {
	h := newUnitHost(t, nil)
	h.files[oldVersions.KubeAPI] = release("other")
	h.switching = t.TempDir()
	h.settle()
	if len(h.restarts) > 0 {
		t.Fatalf("restarts %v", h.restarts)
	}
	if err := os.Remove(h.switching); err != nil {
		t.Fatal(err)
	}
	h.settle()
	h.runs("other")
}

// TestUnitsThatCannotBeInstalled: the kubelet runs on, and another release can still be installed.
func TestUnitsThatCannotBeInstalled(t *testing.T) {
	for name, breaks := range map[string]func(*unitHost){
		"timer":  func(h *unitHost) { h.runAfter = errors.New("no transient units") },
		"reload": func(h *unitHost) { h.reload = errors.New("no reload") },
		"write": func(h *unitHost) {
			if os.Geteuid() == 0 {
				h.t.Skip("root can write everywhere")
			}
			if err := errors.Join(os.Remove(filepath.Join(h.units, failedUnit)), os.Chmod(h.units, 0o555)); err != nil {
				h.t.Fatal(err)
			}
			h.t.Cleanup(func() { _ = os.Chmod(h.units, 0o755) })
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newUnitHost(t, nil)
			h.t = t
			h.files[oldVersions.KubeAPI] = release("other")
			breaks(h)
			for range 3 {
				if err := h.agent().Reconcile(t.Context()); err == nil {
					t.Fatal("no error")
				}
			}
			if slices.Contains(h.restarts, unit(Kubelet)) {
				t.Errorf("restarts %v", h.restarts)
			}
			h.setNode(func(n *corev1.Node) { n.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(newTarget) })
			_ = h.agent().Reconcile(t.Context()) // without a timer the switch fails, after the download
			if !slices.Contains(h.fetched, Artifact{KubeAPI, newVersions.KubeAPI}) {
				t.Error("the other release is not tried")
			}
		})
	}
}

func TestFilesErrors(t *testing.T) {
	h := newUnitHost(t, &newTarget)
	h.reload = errors.New("no D-Bus")
	a := h.agent()
	for a.Version == oldVersions.KubeAPI {
		if err := a.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		a = h.agent()
	}
	if err := a.Reconcile(t.Context()); err == nil {
		t.Fatal("no error")
	}
	if got, _ := decode[edgev1.Versions](h.node(), edgev1.AnnotationVersion); got == newVersions {
		t.Error("the versions are reported without the files")
	}
	h.reload = nil
	h.settle()
	h.want(newVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
	h.runs(newVersions.KubeAPI)
}

// TestOtherHosts: units that join.sh has not installed are not ours.
func TestOtherHosts(t *testing.T) {
	h := newUnitHost(t, &newTarget)
	if err := os.Remove(filepath.Join(h.units, unit(Kubelet))); err != nil {
		t.Fatal(err)
	}
	h.settle()
	h.want(newVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
	if slices.Contains(h.restarts, "reload") {
		t.Error("units installed")
	}
}

func TestDropInWithACommand(t *testing.T) {
	h := newUnitHost(t, nil)
	for name, content := range map[string]string{"a.conf": "[Service]\nExecStartPre=x\n", "b.conf": "[Service]\nExecStart=\nExecStart=x\n"} {
		dir := filepath.Join(h.units, unit(KubeAPI)+".d")
		if err := errors.Join(os.MkdirAll(dir, 0o755), os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	h.settle()
	c := nodes.Condition(h.node(), edgev1.ConditionEdgeSoftwareCurrent)
	if c.Status != corev1.ConditionTrue || !strings.Contains(c.Message, "b.conf") || strings.Contains(c.Message, "a.conf") {
		t.Errorf("%+v", c)
	}
}
