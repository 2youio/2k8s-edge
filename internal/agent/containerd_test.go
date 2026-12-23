package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func writeProc(t *testing.T, proc string, pid, parent int, cmdline ...string) {
	t.Helper()
	dir := filepath.Join(proc, fmt.Sprint(pid))
	stat := fmt.Sprintf("%d (a) b c) S %d 1 1 0 -1 4194560 1 0 0 0 0 0 0 0 20 0 1 0 %d 1 1\n", pid, parent, 1000+pid)
	if err := errors.Join(os.MkdirAll(dir, 0o755), os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644),
		os.WriteFile(filepath.Join(dir, "cmdline"), []byte(strings.Join(cmdline, "\x00")+"\x00"), 0o644),
		os.WriteFile(filepath.Join(dir, "environ"), []byte("A=PATH=/x\x00PATH=/usr/bin:/bin\x00"), 0o644)); err != nil {
		t.Fatal(err)
	}
}

func TestUnitOfContainerd(t *testing.T) {
	proc := t.TempDir()
	writeProc(t, proc, 7, 1)
	show := "ExecStart={ path=/usr/bin/containerd ; argv[]=/usr/bin/containerd --config /etc/c.toml ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=7 ; code=(null) ; status=0/0 }\nMainPID=7\nLoadState=loaded\nKillMode=process\n"
	h := HostContainerd{Proc: proc, Run: func(_ context.Context, name string, args ...string) (string, error) {
		if got := name + " " + strings.Join(args, " "); got != "systemctl show --property=LoadState,KillMode,MainPID,ExecStart containerd.service" {
			t.Errorf("runs %q", got)
		}
		return show, nil
	}}
	want := ContainerdUnit{Loaded: true, KillMode: "process", Path: "/usr/bin/containerd", ExecStart: "/usr/bin/containerd --config /etc/c.toml", SearchPath: "/usr/bin:/bin"}
	if u, err := h.Unit(t.Context()); err != nil || u != want {
		t.Errorf("%+v, %v", u, err)
	}
	show = strings.Replace(show, "MainPID=7", "MainPID=0", 1)
	if _, err := h.Unit(t.Context()); err == nil {
		t.Error("a containerd that does not run has a PATH")
	}
	show = "LoadState=not-found\nMainPID=0\n"
	if u, err := h.Unit(t.Context()); err != nil || u.Loaded {
		t.Errorf("%+v, %v", u, err)
	}
}

func TestConfigWithoutAFile(t *testing.T) {
	var calls []string
	h := HostContainerd{Run: func(_ context.Context, name string, args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		if len(calls) == 1 {
			return "containerd: failed to load TOML: /etc/containerd/config.toml: open /etc/containerd/config.toml: no such file or directory", errors.New("exit status 1")
		}
		return "version = 2", nil
	}}
	if out, err := h.Config(t.Context(), "containerd", []string{"--log-level", "info"}); err != nil || out != "version = 2" ||
		!slices.Equal(calls, []string{"--log-level info config dump", "--log-level info --config /dev/null config dump"}) {
		t.Errorf("%q, %v, %q", out, err, calls)
	}
}

func TestNamespaces(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ctr"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	h := HostContainerd{Run: func(_ context.Context, name string, args ...string) (string, error) {
		if name != filepath.Join(dir, "ctr") {
			t.Errorf("runs %s", name)
		}
		switch strings.Join(args[2:], " ") {
		case "namespaces list -q":
			return "default\nk8s.io\nmoby\n", nil
		case "-n moby containers list -q":
			return "a\nb\n", nil
		case "-n default containers list -q":
			return "\n", nil
		}
		return "", errors.New("unknown command")
	}}
	if got, err := h.Namespaces(t.Context(), t.TempDir(), dir); err != nil || !slices.Equal(got, []string{"moby"}) {
		t.Errorf("%v, %v", got, err)
	}
}

func TestShims(t *testing.T) {
	proc := t.TempDir()
	serves := func(ns, id, address string) []string {
		return []string{"/opt/x/" + shimName, "-namespace", ns, "-id", id, "-address", address}
	}
	writeProc(t, proc, 1, 0, "/sbin/init")
	writeProc(t, proc, 10, 1, serves("k8s.io", "a", containerdSocket)...)
	writeProc(t, proc, 11, 10, "/pause")
	writeProc(t, proc, 12, 10, "sh")
	writeProc(t, proc, 20, 1, append(serves("k8s.io", "b", containerdSocket), "-debug")...)
	writeProc(t, proc, 30, 1, serves("moby", "c", containerdSocket)...)
	writeProc(t, proc, 40, 1, serves("k8s.io", "d", "/run/other.sock")...)
	writeProc(t, proc, 50, 1, append(serves("k8s.io", "e", containerdSocket), "-bundle", "/x", "delete")...)
	writeProc(t, proc, 60, 1, "sh", shimName)
	h := HostContainerd{Proc: proc}
	got, err := h.Shims(t.Context())
	slices.SortFunc(got, func(a, b Shim) int { return a.PID - b.PID })
	want := []Shim{{ShimProcess{10, 1010}, "k8s.io", "a", 2}, {ShimProcess{20, 1020}, "k8s.io", "b", 0}, {ShimProcess{30, 1030}, "moby", "c", 0}}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("%+v, %v", got, err)
	}
}

func TestEndShim(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc")
	}
	for _, kill := range []bool{false, true} {
		cmd := exec.Command("sleep", "60")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		h := HostContainerd{}
		_, start, err := h.stat(cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.EndShim(t.Context(), ShimProcess{cmd.Process.Pid, start + 1}, kill); err != nil {
			t.Error(err)
		}
		if _, _, err := h.stat(cmd.Process.Pid); err != nil {
			t.Fatal("ended another process than the one that was meant")
		}
		if err := h.EndShim(t.Context(), ShimProcess{cmd.Process.Pid, start}, kill); err != nil {
			t.Error(err)
		}
		if err := cmd.Wait(); err == nil {
			t.Error("not ended")
		}
		if err := h.EndShim(t.Context(), ShimProcess{cmd.Process.Pid, start}, kill); err != nil {
			t.Errorf("one that has ended: %v", err)
		}
	}
}

// criServer is a containerd that has one image.
type criServer struct {
	cri.UnimplementedRuntimeServiceServer
	cri.UnimplementedImageServiceServer
	calls []string
	bad   string
	noV1  bool
	// config is what RuntimeConfig fails with.
	config error
}

func (s *criServer) RuntimeConfig(context.Context, *cri.RuntimeConfigRequest) (*cri.RuntimeConfigResponse, error) {
	return &cri.RuntimeConfigResponse{}, s.config
}

func (s *criServer) call(format string, args ...any) error {
	c := fmt.Sprintf(format, args...)
	s.calls = append(s.calls, c)
	if s.bad != "" && strings.HasPrefix(c, s.bad) {
		return errors.New("bad " + s.bad)
	}
	return nil
}

func (s *criServer) Version(context.Context, *cri.VersionRequest) (*cri.VersionResponse, error) {
	if s.noV1 {
		return nil, grpcstatus.Error(codes.Unimplemented, "unknown service runtime.v1.RuntimeService")
	}
	return &cri.VersionResponse{RuntimeName: "containerd", RuntimeVersion: "v2.3.8"}, s.call("version")
}

func (s *criServer) RunPodSandbox(_ context.Context, r *cri.RunPodSandboxRequest) (*cri.RunPodSandboxResponse, error) {
	l := r.Config.Linux
	return &cri.RunPodSandboxResponse{PodSandboxId: "s1"}, s.call("run %s %s", l.CgroupParent, l.SecurityContext.NamespaceOptions.Network)
}

func (s *criServer) StopPodSandbox(_ context.Context, r *cri.StopPodSandboxRequest) (*cri.StopPodSandboxResponse, error) {
	return &cri.StopPodSandboxResponse{}, s.call("stop %s", r.PodSandboxId)
}

func (s *criServer) RemovePodSandbox(_ context.Context, r *cri.RemovePodSandboxRequest) (*cri.RemovePodSandboxResponse, error) {
	return &cri.RemovePodSandboxResponse{}, s.call("remove %s", r.PodSandboxId)
}

func (s *criServer) ListPodSandbox(_ context.Context, r *cri.ListPodSandboxRequest) (*cri.ListPodSandboxResponse, error) {
	if r.Filter.GetState().GetState() != cri.PodSandboxState_SANDBOX_READY || r.Filter.GetState() == nil {
		return nil, errors.New("asked for all")
	}
	return &cri.ListPodSandboxResponse{Items: []*cri.PodSandbox{{Id: "a"}}}, nil
}

func (s *criServer) ImageStatus(_ context.Context, r *cri.ImageStatusRequest) (*cri.ImageStatusResponse, error) {
	out := &cri.ImageStatusResponse{}
	if r.Image.Image == "there" {
		out.Image = &cri.Image{Id: "x"}
	}
	return out, nil
}

func (s *criServer) PullImage(_ context.Context, r *cri.PullImageRequest) (*cri.PullImageResponse, error) {
	return &cri.PullImageResponse{}, s.call("pull %s", r.Image.Image)
}

func TestCRI(t *testing.T) {
	dir, err := os.MkdirTemp("", "cri") // a socket's path must be short
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	h := HostContainerd{Socket: filepath.Join(dir, "s")}
	if _, err := h.Version(t.Context()); err == nil {
		t.Error("a containerd that does not run has a version")
	}
	l, err := net.Listen("unix", h.Socket)
	if err != nil {
		t.Fatal(err)
	}
	s, server := &criServer{}, grpc.NewServer()
	cri.RegisterRuntimeServiceServer(server, s)
	cri.RegisterImageServiceServer(server, s)
	go func() { _ = server.Serve(l) }()
	defer server.Stop()

	if v, err := h.Version(t.Context()); err != nil || v != "v2.3.8" {
		t.Errorf("%q, %v", v, err)
	}
	if ids, err := h.ReadySandboxes(t.Context()); err != nil || !slices.Equal(ids, []string{"a"}) {
		t.Errorf("%v, %v", ids, err)
	}
	s.calls = nil
	if err := errors.Join(h.Pull(t.Context(), "there"), h.Pull(t.Context(), "new"), h.Sandbox(t.Context(), true), h.Sandbox(t.Context(), false)); err != nil {
		t.Error(err)
	}
	if want := []string{"pull new", "run system.slice NODE", "stop s1", "remove s1", "run /system.slice NODE", "stop s1", "remove s1"}; !slices.Equal(s.calls, want) {
		t.Errorf("calls %q", s.calls)
	}
	for bad, want := range map[string]string{"run": "it starts no pod: ", "stop": "it does not end a pod: ", "remove": "it does not end a pod: "} {
		s.bad = bad
		if err := h.Sandbox(t.Context(), true); !strings.HasPrefix(fmt.Sprint(err), want) {
			t.Errorf("%s: %v", bad, err)
		}
	}
	s.bad = ""
	for _, tc := range []struct {
		kubelet string
		noV1    bool
		config  error
		want    string
	}{
		{"v1.39.0", false, nil, ""},
		{"v1.38.4", false, grpcstatus.Error(codes.Unimplemented, "unknown method"), ""},
		{"v1.39.0", false, grpcstatus.Error(codes.Unimplemented, "unknown method"), "containerd v2.3.8 is too old for the kubelet v1.39.0, which needs 2.0 or later"},
		{"v1.39.0", false, errors.New("later"), "ask containerd for its config: rpc error: code = Unknown desc = later"},
		{"v1.34.2", true, nil, "containerd has no CRI v1 for the kubelet v1.34.2: it is older than 1.6, or its plugin cri is off"},
		{"newest", false, nil, `could not parse "newest" as version`},
	} {
		s.noV1, s.config = tc.noV1, tc.config
		if err := h.Fits(t.Context(), tc.kubelet); tc.want == "" && err != nil || tc.want != "" && (err == nil || err.Error() != tc.want) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}
