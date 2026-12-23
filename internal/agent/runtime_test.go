package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// runtimeHost is a host with containerd 1.7.36 of its own.
type runtimeHost struct {
	*unitHost
	unit        ContainerdUnit
	command     string            // of the host's own
	bin         string            // has its shim, and is the first in its PATH
	own         string            // its version
	version     string            // of the containerd that runs
	search      string            // the PATH that it was started with
	overrides   string            // a PATH that something else gives it
	dumps       map[string]string // the config by version of containerd; "" is an error
	namespaces  []string
	pulls       []string
	pullErr     error
	sandboxes   []bool // the drivers of those that were started
	free, total uint64
	ready       []string
	readyAsked  int
	shims       []Shim
	ended       []string
}

const hostPath = "/usr/sbin:/usr/bin"

func dumpOf(driver, more string) string {
	return fmt.Sprintf(`version = 3
[plugins]
  [plugins.'io.containerd.cri.v1.images'.pinned_images]
    sandbox = 'registry.k8s.io/pause:3.10'
  [plugins.'io.containerd.cri.v1.runtime'.containerd]
    default_runtime_name = 'runc'
    [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes]
      [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc]
        runtime_type = 'io.containerd.runc.v2'
        runtime_path = ''
        [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc.options]
          BinaryName = ''
          SystemdCgroup = %s
%s`, driver, more)
}

func newRuntimeHost(t *testing.T, target *edgev1.Target) *runtimeHost {
	h := &runtimeHost{unitHost: newUnitHost(t, target), own: "1.7.36", command: "/usr/bin/containerd --config /etc/c.toml",
		unit:  ContainerdUnit{Loaded: true, KillMode: "process"},
		dumps: map[string]string{"1.7.36": dumpOf("true", ""), "2.3.8": dumpOf("true", ""), "2.2.2": dumpOf("true", "")},
		free:  4 << 30, total: 8 << 30}
	h.files = nil
	h.bin = h.t.TempDir()
	if err := os.WriteFile(filepath.Join(h.bin, shimName), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	h.startContainerd = h.start
	if err := h.start(); err != nil {
		t.Fatal(err)
	}
	return h
}

var linksOfPath = regexp.MustCompile(`(?m)^Environment=PATH=(.*)$`)

// start runs containerd by the drop-in, as systemd does.
func (h *runtimeHost) start() error {
	b, _ := os.ReadFile(h.agent().dropinPath())
	h.version, h.search = h.own, h.bin+":"+hostPath
	if m := linksOfPath.FindStringSubmatch(string(b)); m != nil {
		h.search = m[1]
	}
	if h.overrides != "" {
		h.search = h.overrides
	}
	if strings.Contains(string(b), "ExecStart=") {
		if s, err := os.ReadFile(filepath.Join(h.dir, "containerd", "containerd")); err == nil {
			h.version = strings.TrimPrefix(string(s), "containerd ")
		}
	}
	if h.bad["start "+h.version] {
		h.version = ""
		return errors.New("Job for containerd.service failed")
	}
	return nil
}

func (h *runtimeHost) runc() string {
	for dir := range strings.SplitSeq(h.search, ":") {
		if !strings.HasPrefix(dir, h.dir) {
			continue // the machine that runs the test may have one there
		}
		if s, err := os.ReadFile(filepath.Join(dir, "runc")); err == nil {
			return strings.TrimPrefix(string(s), "runc ")
		}
	}
	return "host"
}

func (h *runtimeHost) Unit(context.Context) (ContainerdUnit, error) {
	u := h.unit
	u.SearchPath = h.search
	if _, err := os.Stat(h.agent().dropinPath()); err == nil {
		u.Path, u.ExecStart = "/bin/sh", "/bin/sh -c if [ -x"
	} else {
		u.Path, u.ExecStart = strings.Fields(h.command)[0], h.command
	}
	return u, nil
}

func (h *runtimeHost) Config(_ context.Context, containerd string, args []string) (string, error) {
	version := h.own
	if b, err := os.ReadFile(containerd); err == nil && strings.HasPrefix(containerd, h.dir) {
		version = strings.TrimPrefix(string(b), "containerd ")
	}
	if got := strings.Join(args, " "); got != "--config /etc/c.toml" {
		return "", fmt.Errorf("arguments %q", got)
	}
	if h.dumps[version] == "" {
		return "", errors.New("bad TOML")
	}
	return h.dumps[version], nil
}

func (h *runtimeHost) Version(context.Context) (string, error) {
	if h.version == "" {
		return "", errors.New("connection refused")
	}
	return "v" + h.version, nil
}

func (h *runtimeHost) Namespaces(context.Context, ...string) ([]string, error) {
	return h.namespaces, nil
}

func (h *runtimeHost) Pull(_ context.Context, image string) error {
	h.pulls = append(h.pulls, image)
	return h.pullErr
}

func (h *runtimeHost) Sandbox(_ context.Context, systemd bool) error {
	h.sandboxes = append(h.sandboxes, systemd)
	if h.bad["runc "+h.runc()] || h.bad["containerd "+h.version] {
		return errors.New("runc create failed")
	}
	return nil
}

func (h *runtimeHost) ReadySandboxes(context.Context) ([]string, error) {
	h.readyAsked++
	return h.ready, nil
}
func (h *runtimeHost) Shims(context.Context) ([]Shim, error) { return h.shims, nil }
func (h *runtimeHost) EndShim(_ context.Context, p ShimProcess, kill bool) error {
	h.ended = append(h.ended, fmt.Sprint(p.PID, kill))
	return nil
}
func (h *runtimeHost) Log(context.Context) string                 { return "panic: no" }
func (h *runtimeHost) Space(string) (free, total uint64, _ error) { return h.free, h.total, nil }

func (h *runtimeHost) agent() *Agent {
	a := h.unitHost.agent()
	a.Runtime = h
	return a
}

func (h *runtimeHost) settle() {
	h.t.Helper()
	for range 8 {
		if err := h.agent().Reconcile(h.t.Context()); err != nil {
			h.t.Fatal(err)
		}
		if !h.wantSelf {
			return
		}
	}
	h.t.Fatal("the agent keeps restarting itself")
}

// runs checks what the Node says, and what runs.
func (h *runtimeHost) runs(v edgev1.Versions, status corev1.ConditionStatus, reason, msg string) {
	h.t.Helper()
	h.want(v, status, reason, msg)
	want := v.Containerd
	if want == "host" {
		want = h.own
	}
	if h.version != want || h.runc() != v.Runc {
		h.t.Errorf("containerd %s and runc %s run, want %+v", h.version, h.runc(), v)
	}
	_, err := os.Stat(h.agent().dropinPath())
	if own := v.Containerd == "host" && v.Runc == "host"; own == (err == nil) {
		h.t.Errorf("drop-in: %v", err)
	}
	if st, err := h.agent().loadState(); err != nil || st.Pending != nil {
		h.t.Errorf("state %+v, %v", st, err)
	}
}

func with(v edgev1.Versions, containerd, runc string) edgev1.Versions {
	v.Containerd, v.Runc = containerd, runc
	return v
}

func targetOf(upgrade string, v edgev1.Versions) *edgev1.Target {
	return &edgev1.Target{Upgrade: upgrade, Build: "2027.01", Versions: v}
}

func (h *runtimeHost) setTarget(t *edgev1.Target) {
	h.t.Helper()
	h.setNode(func(n *corev1.Node) { n.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(*t) })
}

func TestRuntimeIsTheHostsOwn(t *testing.T) {
	h := newRuntimeHost(t, &newTarget)
	h.settle()
	h.runs(with(newVersions, "host", "host"), corev1.ConditionTrue, edgev1.ReasonCurrent, "")
	if slices.Contains(h.restarts, containerdUnit) || len(h.sandboxes)+len(h.pulls) > 0 {
		t.Errorf("restarts %v, sandboxes %v, pulls %v", h.restarts, h.sandboxes, h.pulls)
	}
}

func TestRuntimeUpgrade(t *testing.T) {
	h := newRuntimeHost(t, targetOf("u1", with(newVersions, "2.3.8", "1.5.3")))
	h.settle()
	h.runs(with(newVersions, "2.3.8", "1.5.3"), corev1.ConditionTrue, edgev1.ReasonCurrent, "containerd 2.3.8, runc 1.5.3")
	if got := strings.Join(h.restarts, ","); !strings.HasPrefix(got, "reload,containerd.service,kubelet.service,kubelet.service,2k8s-kube-api.service") {
		t.Errorf("restarts %s", got)
	}
	if !slices.Equal(h.sandboxes, []bool{true}) || !slices.Equal(h.pulls, []string{"registry.k8s.io/pause:3.10"}) {
		t.Errorf("sandboxes %v, pulls %v", h.sandboxes, h.pulls)
	}
	files, _ := filepath.Glob(filepath.Join(h.dir, "containerd-2.3.8", "*"))
	if len(files) != 4 { // with the sum
		t.Errorf("files %v", files)
	}

	n := len(h.restarts)
	h.setTarget(targetOf("u2", newVersions)) // it names none: they stay
	h.settle()
	h.setTarget(targetOf("u3", with(newVersions, "2.3.8", "")))
	h.settle()
	h.runs(with(newVersions, "2.3.8", "1.5.3"), corev1.ConditionTrue, edgev1.ReasonCurrent, "")
	if len(h.restarts) != n {
		t.Errorf("restarts %v", h.restarts[n:])
	}

	h.dumps["2.3.9"], h.dumps["2.4.0"] = h.dumps["2.3.8"], h.dumps["2.3.8"]
	for _, v := range []string{"2.3.9", "2.4.0"} {
		h.setTarget(targetOf("to "+v, with(newVersions, v, "")))
		h.settle()
		h.runs(with(newVersions, v, "1.5.3"), corev1.ConditionTrue, edgev1.ReasonCurrent, "")
	}
	if dirs, _ := filepath.Glob(filepath.Join(h.dir, "containerd-*")); len(dirs) != 2 {
		t.Errorf("versions %v, want this one and that of before", dirs)
	}

	h.setTarget(targetOf("back", with(newVersions, "host", "host")))
	h.settle()
	h.runs(with(newVersions, "host", "host"), corev1.ConditionTrue, edgev1.ReasonCurrent, "")
	// Containerd looks there for the shims of the pods that it has started meanwhile.
	noted := filepath.Join(h.agent().linkPath(Containerd), shimName)
	if got, err := filepath.EvalSymlinks(noted); err != nil || strings.HasPrefix(got, h.dir) {
		t.Errorf("the shim of these pods is %q, %v", got, err)
	}

	h.setTarget(targetOf("runc", with(newVersions, "host", "1.5.3"))) // which the host's own must not hide
	h.settle()
	h.runs(with(newVersions, "host", "1.5.3"), corev1.ConditionTrue, edgev1.ReasonCurrent, "")
	h.setTarget(targetOf("again", with(newVersions, "2.3.8", "")))
	h.settle()
	h.runs(with(newVersions, "2.3.8", "1.5.3"), corev1.ConditionTrue, edgev1.ReasonCurrent, "")
	if _, err := os.Stat(noted); err != nil {
		t.Error(err)
	}
}

// TestHostWithoutShim: a link that leads nowhere would be the first in the PATH of the next containerd.
func TestHostWithoutShim(t *testing.T) {
	a := &Agent{Dir: t.TempDir()}
	h := hostCommand{Path: filepath.Join(t.TempDir(), "containerd"), Search: t.TempDir()}
	if err := os.Mkdir(a.path(Containerd, "2.3.8"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(a.linkContainerd("2.3.8", h), a.linkContainerd("", h)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(a.linkPath(Containerd)); err == nil {
		t.Error("the link is left")
	}
}

func TestOnlyRunc(t *testing.T) {
	h := newRuntimeHost(t, targetOf("u1", with(oldVersions, "", "1.5.3")))
	h.settle()
	h.runs(with(oldVersions, "host", "1.5.3"), corev1.ConditionTrue, edgev1.ReasonCurrent, "")
	h.setTarget(targetOf("u2", with(oldVersions, "2.3.8", "")))
	h.settle()
	h.runs(with(oldVersions, "2.3.8", "1.5.3"), corev1.ConditionTrue, edgev1.ReasonCurrent, "")
}

// TestRuntimeRefused: before anything is stopped or, where that can be told, downloaded.
func TestRuntimeRefused(t *testing.T) {
	const options = "[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.other"
	for want, c := range map[string]struct {
		prepare func(*runtimeHost)
		fetched int
	}{
		"has no containerd.service":                     {func(h *runtimeHost) { h.unit.Loaded = false }, 0},
		"KillMode=control-group":                        {func(h *runtimeHost) { h.unit.KillMode = "control-group" }, 0},
		"in the namespace moby":                         {func(h *runtimeHost) { h.namespaces = []string{"moby"} }, 0},
		"starts /usr/bin/wrapper, not containerd":       {func(h *runtimeHost) { h.command = "/usr/bin/wrapper --config /etc/c.toml" }, 0},
		"that a drop-in cannot take over":               {func(h *runtimeHost) { h.command += " --log-level=$LEVEL" }, 0},
		"containerd v1.6.9 cannot become 2.3.8":         {func(h *runtimeHost) { h.own, h.version = "1.6.9", "1.6.9" }, 0},
		"is too full: 900 MiB of 8192 are free, and it": {func(h *runtimeHost) { h.free = 900 << 20 }, 0},
		"does not read the host's config: bad TOML":     {func(h *runtimeHost) { h.dumps["2.3.8"] = "" }, 2},
		"has no runtime with the host's config":         {func(h *runtimeHost) { h.dumps["2.3.8"] = "version = 3" }, 2},
		"another cgroup driver for the runtime runc":    {func(h *runtimeHost) { h.dumps["2.3.8"] = dumpOf("false", "") }, 2},
		"names /usr/sbin/runc: with a full path the new": {func(h *runtimeHost) {
			h.dumps["2.3.8"] = dumpOf("true", options+"]\nruntime_type = 'io.containerd.runc.v2'\n"+options+".options]\nBinaryName = '/usr/sbin/runc'\n")
		}, 2},
		"names /usr/bin/shim: with a full path the new": {func(h *runtimeHost) {
			h.dumps["2.3.8"] = dumpOf("true", options+"]\nruntime_type = 'io.containerd.runc.v2'\nruntime_path = '/usr/bin/shim'\n")
		}, 2},
		"the runtime other in containerd's config is of": {func(h *runtimeHost) {
			h.dumps["2.3.8"] = dumpOf("true", options+"]\nruntime_type = 'io.containerd.runc.v1'\n")
		}, 2},
	} {
		t.Run(want, func(t *testing.T) {
			target := targetOf("u1", with(oldVersions, "2.3.8", "1.5.3"))
			h := newRuntimeHost(t, target)
			c.prepare(h)
			if err := h.start(); err != nil {
				t.Fatal(err)
			}
			h.settle()
			h.runs(with(oldVersions, "host", "host"), corev1.ConditionFalse, edgev1.ReasonRefused, want)
			if len(h.restarts) > 0 || len(h.fetched) != c.fetched || h.failedTarget() != nodes.Encode(*target) {
				t.Errorf("restarts %v, fetched %v, failed %q", h.restarts, h.fetched, h.failedTarget())
			}
			if left, _ := filepath.Glob(filepath.Join(h.dir, "*-[0-9]*")); len(left) > 0 {
				t.Errorf("left on the disk: %v", left)
			}
		})
	}
}

func TestPauseImageOfTheNewContainerd(t *testing.T) {
	h := newRuntimeHost(t, targetOf("u1", with(oldVersions, "2.3.8", "")))
	h.pullErr = errors.New("no route to host")
	h.settle()
	h.runs(with(oldVersions, "host", "host"), corev1.ConditionFalse, edgev1.ReasonFetchFailed, "registry.k8s.io/pause:3.10, which the new containerd needs for each pod: no route")
	if n := len(h.fetched); n != 1 {
		t.Errorf("fetched %d times", n)
	}
	h.settle()
	if len(h.fetched) != 1 {
		t.Error("the next pass has removed it and fetched it again")
	}
	h.pullErr = nil // it is no fault of the host: it is tried again
	h.settle()
	h.runs(with(oldVersions, "2.3.8", "host"), corev1.ConditionTrue, edgev1.ReasonCurrent, "")
}

// TestRuntimeRolledBack: whatever does not work, the host has all of before again.
func TestRuntimeRolledBack(t *testing.T) {
	for bad, want := range map[string]string{
		"start 2.3.8":      "containerd 2.3.8 and runc 1.5.3: Job for containerd.service failed; its log ends with: panic: no; the host's own containerd and the host's own runc were restored",
		"containerd 2.3.8": "not healthy within 5m0s: runc create failed",
		"runc 1.5.3":       "runc create failed",
		"PATH":             "something but the unit sets it",
		"v1.34.2":          "kubelet v1.34.2: not healthy within 5m0s: connection refused; the previous kubelet was restored; the host's own containerd",
		"0.9.0":            "2k8s-kube-api 0.9.0: not healthy within 4m30s",
	} {
		t.Run(bad, func(t *testing.T) {
			target := targetOf("u1", with(newVersions, "2.3.8", "1.5.3"))
			h := newRuntimeHost(t, target)
			h.bad[bad] = true
			if bad == "PATH" {
				h.overrides = "/usr/bin"
			}
			start := h.clk.Now()
			h.settle()
			h.runs(with(oldVersions, "host", "host"), corev1.ConditionFalse, edgev1.ReasonRolledBack, want)
			if bad == "PATH" && h.clk.Since(start) > time.Minute {
				t.Error("waited for what cannot change")
			}
			if len(h.sandboxes) > 20 {
				t.Errorf("%d sandboxes", len(h.sandboxes))
			}
			if _, err := os.Stat(filepath.Join(h.agent().linkPath(Containerd), shimName)); err != nil {
				t.Errorf("the shim of pods that 2.3.8 has started: %v", err)
			}
			c := nodes.Condition(h.node(), edgev1.ConditionEdgeSoftwareCurrent)
			if !strings.Contains(c.Message, "what containerd 2.3.8 had started is started again") {
				t.Errorf("message %q", c.Message)
			}
			n := len(h.restarts)
			h.settle()
			if len(h.restarts) != n {
				t.Error("tried again")
			}
		})
	}
}

// TestRuntimeInterrupted cuts the power at each step: the host ends with the target, and has a containerd that
// starts all the time.
func TestRuntimeInterrupted(t *testing.T) {
	for _, bad := range []string{"", "containerd 2.3.8", "v1.34.2"} {
		done := false
		for n := 1; !done; n++ {
			h := newRuntimeHost(t, targetOf("u1", with(newVersions, "2.3.8", "1.5.3")))
			if bad != "" {
				h.bad[bad] = true
			}
			steps := 0
			step := func() {
				if steps++; steps == n {
					panic(crash{})
				}
			}
			for range 10 {
				a := h.agent()
				a.Systemd, a.saved = cutSystemd{h.host, step}, step
				func() {
					defer func() {
						if r := recover(); r != nil {
							if r != any(crash{}) {
								panic(r)
							}
							_, _ = h.Reload(t.Context()), h.start()
							h.kubelet, h.wantSelf = h.linked(Kubelet), true
							if h.version == "" {
								t.Errorf("cut at %d: no containerd after the reboot", n)
							}
						}
					}()
					if err := a.Reconcile(t.Context()); err != nil {
						t.Fatal(err)
					}
				}()
				if !h.wantSelf {
					break
				}
			}
			done = steps < n
			if bad == "" {
				h.runs(with(newVersions, "2.3.8", "1.5.3"), corev1.ConditionTrue, edgev1.ReasonCurrent, "")
			} else {
				h.runs(with(oldVersions, "host", "host"), corev1.ConditionFalse, edgev1.ReasonRolledBack, "")
			}
			if t.Failed() {
				t.Fatalf("bad %q, cut at step %d", bad, n)
			}
		}
	}
}

func TestRuntimeInterruptedTooOften(t *testing.T) {
	h := newRuntimeHost(t, targetOf("u1", with(oldVersions, "2.3.8", "")))
	for range maxUndone {
		a := h.agent()
		a.Systemd = cutSystemd{h.host, func() {
			if a.linkedOr(Containerd) == "2.3.8" {
				panic(crash{})
			}
		}}
		func() {
			defer func() { _ = recover() }()
			_ = a.Reconcile(t.Context())
		}()
	}
	h.settle()
	h.runs(with(oldVersions, "host", "host"), corev1.ConditionFalse, edgev1.ReasonRolledBack, "interrupted 3 times")
}

func (a *Agent) linkedOr(c Component) string { v, _ := a.linked(c); return v }

func TestFetchRuntime(t *testing.T) {
	h := newRuntimeHost(t, nil)
	art := Artifact{Containerd, "2.3.8"}
	h.content[art] = "tampered"
	if err := h.agent().fetchRuntime(t.Context(), "2027.01", art); !strings.Contains(fmt.Sprint(err), "sha256 is") {
		t.Errorf("%v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(h.dir, "*containerd*")); len(left) > 0 {
		t.Errorf("left: %v", left)
	}
	delete(h.content, art)
	for range 2 {
		if err := h.agent().fetchRuntime(t.Context(), "2027.01", art); err != nil {
			t.Fatal(err)
		}
	}
	if len(h.fetched) != 2 {
		t.Errorf("fetched %v", h.fetched)
	}
	if st, err := os.Stat(filepath.Join(h.dir, "containerd-2.3.8", shimName)); err != nil || st.Mode().Perm() != 0o755 {
		t.Errorf("%v %v", st, err)
	}
	archive := filepath.Join(t.TempDir(), "a")
	if err := os.WriteFile(archive, []byte(strings.Repeat("x", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := unpack(archive, t.TempDir()); err == nil {
		t.Error("unpacked what is no archive")
	}
}

// TestDropin runs the command of the drop-in: without our file, the host's own containerd starts.
func TestDropin(t *testing.T) {
	a, bin := &Agent{Dir: t.TempDir()}, t.TempDir()
	for path, name := range map[string]string{filepath.Join(bin, "containerd"): "host", filepath.Join(a.Dir, "containerd", "containerd"): "ours"} {
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte("#!/bin/sh\necho "+name+" \"$@\"\n"), 0o755)); err != nil {
			t.Fatal(err)
		}
	}
	h := hostCommand{Path: filepath.Join(bin, "containerd"), Args: []string{"--config", "/a b"[:2]}, Search: hostPath}
	content := string(a.dropin(runtimeVersions{Containerd: "2.3.8"}, h))
	_, line, _ := strings.Cut(content, "ExecStart=\nExecStart=/bin/sh -c '")
	run := func() string {
		out, err := exec.Command("/bin/sh", "-c", strings.TrimSuffix(line, "'\n")).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s\n%s", err, out, content)
		}
		return strings.TrimSpace(string(out))
	}
	if got := run(); got != "ours --config /a" {
		t.Errorf("runs %q", got)
	}
	if err := os.RemoveAll(filepath.Join(a.Dir, "containerd")); err != nil {
		t.Fatal(err)
	}
	if got := run(); got != "host --config /a" {
		t.Errorf("without ours, runs %q", got)
	}
	if s := string(a.dropin(runtimeVersions{Runc: "1.5.3"}, h)); strings.Contains(s, "ExecStart") {
		t.Errorf("for runc alone:\n%s", s)
	}
}

func TestSupportedStep(t *testing.T) {
	for step, ok := range map[[2]string]bool{
		{"v1.7.36", "2.3.8"}: true, {"1.7.28-0ubuntu1", "2.0.1"}: true, {"1.7.36", "2.1.0"}: false, {"1.7.36", "2.4.0"}: false,
		{"2.2.1", "2.3.8"}: true, {"2.2.2", "2.2.1"}: true, {"2.3.8", "2.2.2"}: false, {"2.1.0", "2.3.8"}: false, {"unknown", "2.3.8"}: false,
	} {
		if err := supportedStep(step[0], step[1]); (err == nil) != ok {
			t.Errorf("%v: %v", step, err)
		}
	}
}

func TestParseConfigOf17(t *testing.T) {
	c := parseConfig(`version = 2
[plugins]
  [plugins."io.containerd.grpc.v1.cri"]
    sandbox_image = "registry.k8s.io/pause:3.8"
    [plugins."io.containerd.grpc.v1.cri".containerd]
      default_runtime_name = "nvidia"
      [plugins."io.containerd.grpc.v1.cri".containerd.default_runtime]
        runtime_type = ""
        [plugins."io.containerd.grpc.v1.cri".containerd.default_runtime.options]
      [plugins."io.containerd.grpc.v1.cri".containerd.runtimes]
        [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.nvidia]
          runtime_type = "io.containerd.runc.v2"
          [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.nvidia.options]
            SystemdCgroup = true
        [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc]
          runtime_type = "io.containerd.runc.v2"
`)
	if c.defaultRuntime != "nvidia" || c.sandboxImage != "registry.k8s.io/pause:3.8" || !c.systemd("nvidia") || c.systemd("runc") ||
		!slices.Equal(slices.Sorted(maps.Keys(c.runtimes)), []string{"nvidia", "runc"}) {
		t.Errorf("%+v", c)
	}
}

func TestIdleShims(t *testing.T) {
	h := newRuntimeHost(t, nil)
	shim := func(pid int, ns string, children int) Shim {
		return Shim{ShimProcess{pid, uint64(pid)}, ns, fmt.Sprint("s", pid), children}
	}
	h.shims = []Shim{shim(1, "k8s.io", 0), shim(2, "k8s.io", 1), shim(3, "moby", 0), shim(4, "k8s.io", 0), shim(5, "moby", 2)}
	h.ready = []string{"s4"}
	a := h.agent()
	pass := func(after time.Duration) string {
		h.ended = nil
		h.clk.Step(after)
		if err := a.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		return strings.Join(h.ended, ",")
	}
	all := h.shims
	h.shims = all[1:3]
	if err := a.saveState(&state{RuntimeChanged: new(h.clk.Now())}); err != nil {
		t.Fatal(err)
	}
	if pass(0); h.readyAsked > 0 {
		t.Error("asked for the pods without a shim that may be idle")
	}
	h.shims = all
	if err := a.saveState(&state{}); err != nil {
		t.Fatal(err)
	}
	if got := pass(0) + pass(idleFor); got != "" {
		t.Errorf("ended %s without a change of containerd", got)
	}
	if err := a.saveState(&state{RuntimeChanged: new(h.clk.Now())}); err != nil {
		t.Fatal(err)
	}
	if got := pass(0); got != "" {
		t.Errorf("ended %s at first sight", got)
	}
	if got := pass(idleFor); got != "1 false" {
		t.Errorf("ended %q", got)
	}
	h.shims[0].Start++ // another process with this PID
	if got := pass(idleFor); got != "" {
		t.Errorf("ended %q", got)
	}
	if got := pass(5 * idleFor); got != "1 true" {
		t.Errorf("ended %q", got)
	}
	if got := pass(idleShims); got != "" {
		t.Errorf("ended %q long after", got)
	}
}
