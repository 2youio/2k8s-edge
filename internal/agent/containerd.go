package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcstatus "google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/uuid"
	utilversion "k8s.io/apimachinery/pkg/util/version"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// containerdSocket is where the kubelet finds containerd, see deploy/node/kubelet-config.yaml.
const containerdSocket = "/run/containerd/containerd.sock"

const defaultConfig = "/etc/containerd/config.toml"

const (
	criTimeout = 10 * time.Second
	// sandboxTimeout is for the start of a sandbox, pullTimeout for the pause image, of less than 1 MB.
	sandboxTimeout = time.Minute
	pullTimeout    = 2 * time.Minute
)

// HostContainerd is the ContainerRuntime of the host that this process runs on.
type HostContainerd struct {
	Run runner
	// Socket and Proc are the defaults if empty.
	Socket, Proc string
}

func (h HostContainerd) socket() string {
	if h.Socket != "" {
		return h.Socket
	}
	return containerdSocket
}

func (h HostContainerd) proc(path ...string) string {
	root := h.Proc
	if root == "" {
		root = "/proc"
	}
	return filepath.Join(append([]string{root}, path...)...)
}

// execRE matches one command as "systemctl show" prints it.
var execRE = regexp.MustCompile(`^\{ path=(\S+) ; argv\[\]=(.*?) ; ignore_errors=`)

// Unit implements ContainerRuntime.
func (h HostContainerd) Unit(ctx context.Context) (ContainerdUnit, error) {
	var u ContainerdUnit
	out, err := h.Run.run(ctx, "systemctl", "show", "--property=LoadState,KillMode,MainPID,ExecStart", containerdUnit)
	if err != nil {
		return u, err
	}
	pid := ""
	for line := range strings.Lines(out) {
		key, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		switch key {
		case "LoadState":
			u.Loaded = value == "loaded"
		case "KillMode":
			u.KillMode = value
		case "MainPID":
			pid = value
		case "ExecStart":
			if m := execRE.FindStringSubmatch(value); m != nil {
				u.Path, u.ExecStart = m[1], m[2]
			}
		}
	}
	if !u.Loaded {
		return u, nil
	}
	if pid == "" || pid == "0" {
		return u, fmt.Errorf("%s does not run", containerdUnit)
	}
	env, err := os.ReadFile(h.proc(pid, "environ"))
	if err != nil {
		return u, err
	}
	for v := range strings.SplitSeq(string(env), "\x00") {
		if path, ok := strings.CutPrefix(v, "PATH="); ok {
			u.SearchPath = path
		}
	}
	return u, nil
}

// Config implements ContainerRuntime.
func (h HostContainerd) Config(ctx context.Context, containerd string, args []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, criTimeout)
	defer cancel()
	out, err := h.Run.run(ctx, containerd, append(slices.Clone(args), "config", "dump")...)
	if err != nil && strings.Contains(out, defaultConfig+": no such file") { // 1.7 starts without it all the same
		out, err = h.Run.run(ctx, containerd, append(slices.Clone(args), "--config", os.DevNull, "config", "dump")...)
	}
	return out, err
}

// Namespaces implements ContainerRuntime.
func (h HostContainerd) Namespaces(ctx context.Context, dirs ...string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, criTimeout)
	defer cancel()
	ctr := "ctr"
	for _, dir := range dirs {
		if path := filepath.Join(dir, ctr); filepath.IsAbs(path) {
			if _, err := os.Stat(path); err == nil {
				ctr = path
				break
			}
		}
	}
	all, err := h.Run.run(ctx, ctr, "--address", h.socket(), "namespaces", "list", "-q")
	if err != nil {
		return nil, err
	}
	var used []string
	for _, ns := range strings.Fields(all) {
		if ns == criNamespace {
			continue
		}
		containers, err := h.Run.run(ctx, ctr, "--address", h.socket(), "-n", ns, "containers", "list", "-q")
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(containers) != "" {
			used = append(used, ns)
		}
	}
	return used, nil
}

// call runs f with a connection to containerd's CRI.
func (h HostContainerd) call(ctx context.Context, timeout time.Duration, f func(context.Context, *grpc.ClientConn) error) error {
	conn, err := grpc.NewClient("unix://"+h.socket(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := f(ctx, conn); err != nil { // it may have what runc has printed
		return errors.New(brief(err.Error(), 1000))
	}
	return nil
}

// Version implements ContainerRuntime.
func (h HostContainerd) Version(ctx context.Context) (version string, err error) {
	err = h.call(ctx, criTimeout, func(ctx context.Context, c *grpc.ClientConn) error {
		v, err := cri.NewRuntimeServiceClient(c).Version(ctx, &cri.VersionRequest{})
		if err == nil && v.RuntimeName != "containerd" {
			err = fmt.Errorf("%s answers at %s, not containerd", v.RuntimeName, h.socket())
		}
		version = v.GetRuntimeVersion()
		return err
	})
	return version, err
}

// needsRuntimeConfig is the first kubelet that does not start with a containerd without the CRI call RuntimeConfig,
// by what kubelet 1.38 says in its metric cri_losing_support. Each release so far has put it off by one more.
var needsRuntimeConfig = utilversion.MustParseGeneric("1.39")

// Fits returns an error if a kubelet of a version does not start with this containerd.
func (h HostContainerd) Fits(ctx context.Context, kubelet string) error {
	v, err := utilversion.ParseGeneric(kubelet)
	if err != nil {
		return err
	}
	return h.call(ctx, criTimeout, func(ctx context.Context, c *grpc.ClientConn) error {
		runtime := cri.NewRuntimeServiceClient(c)
		r, err := runtime.Version(ctx, &cri.VersionRequest{})
		if grpcstatus.Code(err) == codes.Unimplemented {
			return fmt.Errorf("containerd has no CRI v1 for the kubelet %s: it is older than 1.6, or its plugin cri is off", kubelet)
		}
		if err != nil {
			return fmt.Errorf("ask containerd for its version: %w", err)
		}
		if !v.AtLeast(needsRuntimeConfig) {
			return nil
		}
		_, err = runtime.RuntimeConfig(ctx, &cri.RuntimeConfigRequest{})
		if grpcstatus.Code(err) == codes.Unimplemented {
			return fmt.Errorf("containerd %s is too old for the kubelet %s, which needs 2.0 or later", r.RuntimeVersion, kubelet)
		}
		if err != nil {
			return fmt.Errorf("ask containerd for its config: %w", err)
		}
		return nil
	})
}

// Pull implements ContainerRuntime.
func (h HostContainerd) Pull(ctx context.Context, image string) error {
	return h.call(ctx, pullTimeout, func(ctx context.Context, c *grpc.ClientConn) error {
		images, spec := cri.NewImageServiceClient(c), &cri.ImageSpec{Image: image}
		if st, err := images.ImageStatus(ctx, &cri.ImageStatusRequest{Image: spec}); err != nil || st.Image != nil {
			return err
		}
		_, err := images.PullImage(ctx, &cri.PullImageRequest{Image: spec})
		return err
	})
}

// Sandbox implements ContainerRuntime. It needs containerd, its shim, runc and the pause image, but no CNI. The
// kubelet may see it and remove it too, which does no harm.
func (h HostContainerd) Sandbox(ctx context.Context, systemdCgroup bool) error {
	parent := "/system.slice"
	if systemdCgroup {
		parent = "system.slice"
	}
	cfg := &cri.PodSandboxConfig{
		Metadata: &cri.PodSandboxMetadata{Name: "containerd-check", Namespace: "2k8s-edge", Uid: string(uuid.NewUUID())},
		Linux: &cri.LinuxPodSandboxConfig{CgroupParent: parent, SecurityContext: &cri.LinuxSandboxSecurityContext{
			NamespaceOptions: &cri.NamespaceOption{Network: cri.NamespaceMode_NODE}}},
	}
	id := ""
	err := h.call(ctx, sandboxTimeout, func(ctx context.Context, c *grpc.ClientConn) error {
		r, err := cri.NewRuntimeServiceClient(c).RunPodSandbox(ctx, &cri.RunPodSandboxRequest{Config: cfg})
		id = r.GetPodSandboxId()
		return err
	})
	if err != nil {
		return fmt.Errorf("it starts no pod: %w", err)
	}
	err = h.call(context.WithoutCancel(ctx), sandboxTimeout, func(ctx context.Context, c *grpc.ClientConn) error {
		runtime := cri.NewRuntimeServiceClient(c)
		if _, err := runtime.StopPodSandbox(ctx, &cri.StopPodSandboxRequest{PodSandboxId: id}); err != nil {
			return err
		}
		_, err := runtime.RemovePodSandbox(ctx, &cri.RemovePodSandboxRequest{PodSandboxId: id})
		return err
	})
	if err != nil {
		return fmt.Errorf("it does not end a pod: %w", err)
	}
	return nil
}

// ReadySandboxes implements ContainerRuntime.
func (h HostContainerd) ReadySandboxes(ctx context.Context) (ids []string, err error) {
	err = h.call(ctx, criTimeout, func(ctx context.Context, c *grpc.ClientConn) error {
		l, err := cri.NewRuntimeServiceClient(c).ListPodSandbox(ctx, &cri.ListPodSandboxRequest{Filter: &cri.PodSandboxFilter{
			State: &cri.PodSandboxStateValue{State: cri.PodSandboxState_SANDBOX_READY}}})
		for _, s := range l.GetItems() {
			ids = append(ids, s.Id)
		}
		return err
	})
	return ids, err
}

const shimName = "containerd-shim-runc-v2"

// Shims implements ContainerRuntime.
func (h HostContainerd) Shims(context.Context) ([]Shim, error) {
	dirs, err := filepath.Glob(h.proc("[0-9]*"))
	if err != nil {
		return nil, err
	}
	var shims []Shim
	children := map[int]int{}
	for _, dir := range dirs { // a process may end meanwhile
		pid, err := strconv.Atoi(filepath.Base(dir))
		if err != nil {
			continue
		}
		parent, start, err := h.stat(pid)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue
		} else if err != nil {
			return nil, err // it may be a container
		}
		children[parent]++
		if s, ok := h.shim(pid); ok {
			s.Start = start
			shims = append(shims, s)
		}
	}
	for i := range shims {
		shims[i].Children = children[shims[i].PID]
	}
	return shims, nil
}

// stat returns the parent of a process and its start time.
func (h HostContainerd) stat(pid int) (parent int, start uint64, err error) {
	b, err := os.ReadFile(h.proc(strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, 0, err
	}
	// The name, in parentheses, may have anything in it.
	fields := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+1:]))
	if len(fields) < 20 {
		return 0, 0, fmt.Errorf("%s: %q", h.proc(strconv.Itoa(pid), "stat"), b)
	}
	if parent, err = strconv.Atoi(fields[1]); err != nil {
		return 0, 0, err
	}
	start, err = strconv.ParseUint(fields[19], 10, 64)
	return parent, start, err
}

// shim reads the arguments of a process, if it is a shim of this containerd that serves.
func (h HostContainerd) shim(pid int) (Shim, bool) {
	b, err := os.ReadFile(h.proc(strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return Shim{}, false
	}
	args := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
	if filepath.Base(args[0]) != shimName {
		return Shim{}, false
	}
	flags := map[string]string{}
	for args = args[1:]; len(args) > 0; {
		name, value, joined := strings.Cut(strings.TrimLeft(args[0], "-"), "=")
		switch {
		case !strings.HasPrefix(args[0], "-"):
			return Shim{}, false // a command, such as "delete": it does not serve
		case joined, name == "debug", len(args) == 1:
			args = args[1:]
		default:
			value, args = args[1], args[2:]
		}
		flags[name] = value
	}
	return Shim{ShimProcess: ShimProcess{PID: pid}, Namespace: flags["namespace"], ID: flags["id"]}, flags["address"] == h.socket() && flags["id"] != ""
}

// EndShim implements ContainerRuntime.
func (h HostContainerd) EndShim(_ context.Context, p ShimProcess, kill bool) error {
	proc, err := os.FindProcess(p.PID)
	if err != nil {
		return err
	}
	defer proc.Release()
	// On Linux it holds that process, whatever becomes of the PID: is it the one that was meant?
	if _, start, err := h.stat(p.PID); err != nil || start != p.Start {
		return nil
	}
	sig := syscall.SIGTERM
	if kill {
		sig = syscall.SIGKILL
	}
	if err := proc.Signal(sig); !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}

// Log implements ContainerRuntime.
func (h HostContainerd) Log(ctx context.Context) string {
	const most = 500
	out, err := h.Run.run(ctx, "journalctl", "--no-pager", "--output=cat", "--lines=4", "--unit="+containerdUnit)
	if err != nil {
		return ""
	}
	out = strings.Join(strings.Fields(out), " ")
	return strings.ToValidUTF8(out[max(0, len(out)-most):], "")
}

// Space implements ContainerRuntime.
func (h HostContainerd) Space(dir string) (free, total uint64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}
	return st.Bavail * uint64(st.Bsize), st.Blocks * uint64(st.Bsize), nil
}
