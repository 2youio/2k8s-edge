package agent

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/atomicfile"
)

// ContainerRuntime is what the agent needs of the containerd of its host.
type ContainerRuntime interface {
	// Unit tells how containerd.service runs containerd.
	Unit(ctx context.Context) (ContainerdUnit, error)
	// Config is what the containerd at a path makes of the config that its arguments name, as TOML.
	Config(ctx context.Context, containerd string, args []string) (string, error)
	// Version is that of the containerd that answers the kubelet.
	Version(ctx context.Context) (string, error)
	// Namespaces are the containerd namespaces, but the kubelet's, with containers in them. A ctr is in one of dirs or in PATH.
	Namespaces(ctx context.Context, dirs ...string) ([]string, error)
	// Pull has containerd get an image, unless it is there.
	Pull(ctx context.Context, image string) error
	// Sandbox starts and removes a pod sandbox with the host's network.
	Sandbox(ctx context.Context, systemdCgroup bool) error
	// ReadySandboxes are the IDs of those that run.
	ReadySandboxes(ctx context.Context) ([]string, error)
	// Shims are the processes that keep the containers of this containerd.
	Shims(ctx context.Context) ([]Shim, error)
	// EndShim ends one that has no container, with a SIGKILL if kill is true.
	EndShim(ctx context.Context, p ShimProcess, kill bool) error
	// Log is the end of containerd's journal.
	Log(ctx context.Context) string
	// Space returns the free and the total bytes of a directory's file system.
	Space(dir string) (free, total uint64, err error)
}

// ContainerdUnit is containerd.service.
type ContainerdUnit struct {
	Loaded   bool
	KillMode string
	// ExecStart is the command with its arguments, as systemd shows it.
	Path, ExecStart string
	// SearchPath is the PATH of the process that runs.
	SearchPath string
}

// ShimProcess is a process, and not another one that got its PID later.
type ShimProcess struct {
	PID   int
	Start uint64
}

// Shim is a containerd-shim-runc-v2.
type Shim struct {
	ShimProcess
	// Namespace is containerd's, and ID the sandbox that the shim was made for.
	Namespace, ID string
	// Children is how many processes it has: the first ones of its containers.
	Children int
}

const (
	criNamespace   = "k8s.io"
	containerdUnit = "containerd.service"
	// runtimeSpace is what the downloads and the new files need.
	runtimeSpace = 256 << 20
	// idleShims is how long after a change the agent looks for shims without a container, and idleFor how
	// long one must have had none.
	idleShims = time.Hour
	idleFor   = time.Minute
)

// refuse says why a host cannot get another containerd or runc.
func refuse(format string, args ...any) error {
	return final{edgev1.ReasonRefused, fmt.Errorf(format, args...)}
}

// runtimeVersions are those that replace the host's own; "" is the host's own.
type runtimeVersions struct {
	Containerd string `json:"containerd,omitempty"`
	Runc       string `json:"runc,omitempty"`
}

func (v runtimeVersions) String() string {
	name := func(c Component, version string) string {
		if version == "" {
			return "the host's own " + string(c)
		}
		return string(c) + " " + version
	}
	return name(Containerd, v.Containerd) + " and " + name(Runc, v.Runc)
}

var runtimeVersionRE = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$`)

// hostCommand is how the host starts its own containerd.
type hostCommand struct {
	Path string   `json:"path"`
	Args []string `json:"args,omitempty"`
	// Search is its PATH.
	Search string `json:"search"`
}

// runtimeState is all that is needed to go back to a containerd and a runc.
type runtimeState struct {
	runtimeVersions
	Host hostCommand `json:"host"`
	// Systemd is true for the cgroup driver systemd.
	Systemd bool `json:"systemd,omitempty"`
}

// runtimePlan is a change of containerd and runc; nil is none.
type runtimePlan struct {
	now, want runtimeState
	// old and new are the binaries of containerd.
	old, new string
}

func (p *runtimePlan) artifacts() []Artifact {
	var out []Artifact
	if p != nil && p.want.Containerd != p.now.Containerd && p.want.Containerd != "" {
		out = append(out, Artifact{Containerd, p.want.Containerd})
	}
	if p != nil && p.want.Runc != p.now.Runc && p.want.Runc != "" {
		out = append(out, Artifact{Runc, p.want.Runc})
	}
	return out
}

// ContainerdDropin is the file, among systemd's units, that puts another containerd in the place of the
// host's. deploy/node/join.sh and deploy/kubeedge/convert.sh take it away.
const ContainerdDropin = containerdUnit + ".d/50-2k8s-edge.conf"

func (a *Agent) dropinPath() string {
	return filepath.Join(a.UnitsDir, ContainerdDropin)
}

// installedRuntime returns what is installed: without the drop-in, the host's own.
func (a *Agent) installedRuntime() runtimeVersions {
	if _, err := os.Stat(a.dropinPath()); err != nil {
		return runtimeVersions{}
	}
	c, _ := a.linked(Containerd) // a broken link has no effect: see dropin
	r, _ := a.linked(Runc)
	return runtimeVersions{c, r}
}

// dropin is the file for containerd and runc of some versions. If a file of ours is not there, whatever has
// become of it, the host's own runs.
func (a *Agent) dropin(v runtimeVersions, h hostCommand) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "# Made by the node agent of 2k8s-edge. Without this file the host has its own containerd again:\n# host: %s\n# path: %s\n",
		strings.Join(append([]string{h.Path}, h.Args...), " "), h.Search)
	fmt.Fprintf(&b, "[Service]\nEnvironment=PATH=%s:%s:%s\n", a.linkPath(Containerd), a.linkPath(Runc), h.Search)
	if v.Containerd != "" {
		args, ours := strings.Join(append([]string{""}, h.Args...), " "), filepath.Join(a.linkPath(Containerd), "containerd")
		fmt.Fprintf(&b, "ExecStart=\nExecStart=/bin/sh -c 'if [ -x %s ]; then exec %[1]s%s; fi; exec %s%[2]s'\n", ours, args, h.Path)
	}
	return []byte(b.String())
}

// plain is what needs no quotes in a unit, for systemd and for the shell.
var plain = regexp.MustCompile(`^[A-Za-z0-9_./=:,@+ -]+$`)

// hostCommand returns how the host starts its own containerd, from the drop-in if that is there.
func (a *Agent) hostCommand(u ContainerdUnit) (hostCommand, error) {
	command, search := u.ExecStart, u.SearchPath
	b, err := os.ReadFile(a.dropinPath())
	switch {
	case err == nil:
		command, search = "", ""
		for line := range strings.Lines(string(b)) {
			if s, ok := strings.CutPrefix(line, "# host: "); ok {
				command = strings.TrimSpace(s)
			} else if s, ok := strings.CutPrefix(line, "# path: "); ok {
				search = strings.TrimSpace(s)
			}
		}
	case !errors.Is(err, os.ErrNotExist):
		return hostCommand{}, err
	}
	fields := strings.Fields(command)
	switch {
	case len(fields) == 0 || search == "":
		return hostCommand{}, refuse("cannot tell how %s starts containerd", containerdUnit)
	case !plain.MatchString(command) || !plain.MatchString(search) || strings.Contains(search, " "):
		return hostCommand{}, refuse("%s has characters in containerd's arguments or PATH that a drop-in cannot take over", containerdUnit)
	}
	h := hostCommand{Path: fields[0], Args: fields[1:], Search: search}
	if err == nil {
		return h, nil
	}
	h.Path = u.Path // the argument may be without a directory
	if filepath.Base(h.Path) != "containerd" {
		return h, refuse("%s starts %s, not containerd", containerdUnit, h.Path)
	}
	return h, nil
}

// planRuntime says what a target changes of containerd and runc, and checks all that can be checked without
// the new files. A target that names none leaves them as they are.
func (a *Agent) planRuntime(ctx context.Context, target edgev1.Target) (*runtimePlan, error) {
	if a.Runtime == nil {
		return nil, nil
	}
	p := &runtimePlan{now: runtimeState{runtimeVersions: a.installedRuntime()}}
	p.want = p.now
	set := func(to *string, version string) {
		switch version {
		case "":
		case edgev1.HostsOwn:
			*to = ""
		default:
			*to = version
		}
	}
	set(&p.want.Containerd, target.Containerd)
	set(&p.want.Runc, target.Runc)
	if p.want.runtimeVersions == p.now.runtimeVersions {
		return nil, nil
	}

	u, err := a.Runtime.Unit(ctx)
	switch {
	case err != nil:
		return nil, err
	case !u.Loaded:
		return nil, refuse("the host has no %s", containerdUnit)
	case u.KillMode != "process":
		return nil, refuse("%s has KillMode=%s, not process: a restart would end all containers", containerdUnit, u.KillMode)
	}
	host, err := a.hostCommand(u)
	if err != nil {
		return nil, err
	}
	p.now.Host, p.want.Host = host, host
	p.old, p.new = host.Path, host.Path
	if p.now.Containerd != "" {
		p.old = filepath.Join(a.path(Containerd, p.now.Containerd), "containerd")
	}
	if p.want.Containerd != "" {
		p.new = filepath.Join(a.path(Containerd, p.want.Containerd), "containerd")
	}
	running, err := a.Runtime.Version(ctx)
	if err != nil {
		return nil, fmt.Errorf("containerd does not answer: %w", err)
	}
	// The way back after a failure, which is of no upgrade, may go to an older one, and any to the host's own.
	if target.Upgrade != "" && p.want.Containerd != "" && p.want.Containerd != p.now.Containerd {
		if err := supportedStep(running, p.want.Containerd); err != nil {
			return nil, err
		}
	}
	namespaces, err := a.Runtime.Namespaces(ctx, filepath.Dir(host.Path), a.linkPath(Containerd))
	if err != nil {
		return nil, fmt.Errorf("cannot tell what uses containerd: %w", err)
	}
	if len(namespaces) > 0 {
		return nil, refuse("containerd has containers of others, in the namespace %s", namespaces[0])
	}
	return p, a.makeRoom(ctx, p)
}

// makeRoom removes versions that nothing uses, and refuses when the disk is too full for the new ones.
func (a *Agent) makeRoom(ctx context.Context, p *runtimePlan) error {
	needed := false
	for _, art := range p.artifacts() {
		_, err := os.Stat(filepath.Join(a.path(art.Component, art.Version), sumFile))
		needed = needed || err != nil
	}
	if !needed {
		return nil
	}
	a.prune(ctx, Containerd, p.want.Containerd) // which may be there from the pass before
	a.prune(ctx, Runc, p.want.Runc)
	free, total, err := a.Runtime.Space(a.Dir)
	if err != nil {
		return err
	}
	// Below a tenth the kubelet evicts pods, unless its config has another limit.
	if want := runtimeSpace + total/10; free < want {
		return refuse("the disk of %s is too full: %d MiB of %d are free, and it needs %d", a.Dir, free>>20, total>>20, want>>20)
	}
	return nil
}

// supportedStep refuses what containerd's RELEASES.md does not support: only a patch, the next minor version,
// or from one LTS version to the next.
func supportedStep(from, to string) error {
	f, t := majorMinor(from), majorMinor(to)
	switch {
	case f == [2]int{} || t == [2]int{}:
		return refuse("cannot tell whether containerd %s can become %s", from, to)
	case f == t, f == [2]int{t[0], t[1] - 1}, f == [2]int{1, 7} && (t == [2]int{2, 0} || t == [2]int{2, 3}):
		return nil
	}
	return refuse("containerd %s cannot become %s: only the next minor version, or the next LTS version", from, to)
}

var majorMinorRE = regexp.MustCompile(`^v?([0-9]+)\.([0-9]+)\.`)

func majorMinor(version string) [2]int {
	m := majorMinorRE.FindStringSubmatch(version)
	if m == nil {
		return [2]int{}
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	return [2]int{major, minor}
}

// checkRuntime has the new containerd read the host's config, and gets the image that it needs for each pod.
// The old one is still at work.
func (a *Agent) checkRuntime(ctx context.Context, p *runtimePlan) error {
	if p == nil {
		return nil
	}
	dump := func(containerd string) (criConfig, error) {
		out, err := a.Runtime.Config(ctx, containerd, p.now.Host.Args)
		return parseConfig(out), err
	}
	before, err := dump(p.old)
	if ctx.Err() != nil {
		return ctx.Err()
	} else if err != nil {
		return refuse("the containerd that runs does not read its config: %w", err)
	}
	after := before
	if p.new != p.old {
		after, err = dump(p.new)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	} else if err != nil {
		return refuse("the new containerd does not read the host's config: %w", err)
	}
	if len(after.runtimes) == 0 {
		return refuse("the new containerd has no runtime with the host's config")
	}
	p.now.Systemd, p.want.Systemd = before.systemd(before.defaultRuntime), after.systemd(after.defaultRuntime)
	for name, r := range after.runtimes {
		switch kind := r["runtime_type"]; {
		case kind == "io.containerd.runc.v1" || kind == "io.containerd.runtime.v1.linux":
			if majorMinor(p.want.Containerd)[0] > 1 {
				return refuse("the runtime %s in containerd's config is of the type %s, which containerd %s does not have", name, kind, p.want.Containerd)
			}
		case kind != "io.containerd.runc.v2":
		case before.runtimes[name] != nil && before.systemd(name) != after.systemd(name):
			return refuse("the new containerd would use another cgroup driver for the runtime %s: set SystemdCgroup in containerd's config", name)
		case p.want.Runc != "" && strings.Contains(r["BinaryName"], "/") && filepath.Base(r["BinaryName"]) == "runc":
			return refuse("containerd's config names %s: with a full path the new runc is not used", r["BinaryName"])
		case p.want.Containerd != "" && r["runtime_path"] != "":
			return refuse("containerd's config names %s: with a full path the new shim is not used", r["runtime_path"])
		}
	}
	if after.sandboxImage != "" {
		if err := a.Runtime.Pull(ctx, after.sandboxImage); err != nil {
			return fmt.Errorf("the image %s, which the new containerd needs for each pod: %w", after.sandboxImage, err)
		}
	}
	return nil
}

// criConfig is what the agent needs of containerd's config.
type criConfig struct {
	defaultRuntime, sandboxImage string
	// runtimes have their own values and those of their options.
	runtimes map[string]map[string]string
}

func (c criConfig) systemd(runtime string) bool {
	return c.runtimes[runtime]["SystemdCgroup"] == "true"
}

// parseConfig reads the output of "containerd config dump", of 1.7 as of 2.x.
func parseConfig(dump string) criConfig {
	c := criConfig{runtimes: map[string]map[string]string{}}
	unquote := strings.NewReplacer(`"`, "", "'", "")
	table := ""
	for line := range strings.Lines(dump) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			table = unquote.Replace(strings.Trim(line, "[]"))
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key, value = strings.TrimSpace(key), unquote.Replace(strings.TrimSpace(value))
		_, name, inRuntime := strings.Cut(table, ".containerd.runtimes.")
		switch {
		case !strings.HasPrefix(table, "plugins.io.containerd."):
		case inRuntime:
			name = strings.TrimSuffix(name, ".options")
			if strings.Contains(name, ".") {
				continue
			}
			if c.runtimes[name] == nil {
				c.runtimes[name] = map[string]string{}
			}
			c.runtimes[name][key] = value
		case key == "default_runtime_name":
			c.defaultRuntime = value
		case key == "sandbox_image", key == "sandbox" && strings.HasSuffix(table, ".pinned_images"):
			c.sandboxImage = value
		}
	}
	return c
}

// sumFile has the sum of what a version was made of; it is written last.
const sumFile = "sha256"

// fetchRuntime puts a version of containerd or runc into a directory of its own, whole or not at all.
func (a *Agent) fetchRuntime(ctx context.Context, build string, art Artifact) error {
	dir := a.path(art.Component, art.Version)
	have, herr := os.ReadFile(filepath.Join(dir, sumFile))
	want, err := a.Fetcher.Digest(ctx, build, art)
	if err != nil {
		if herr == nil && ctx.Err() == nil {
			return nil
		}
		return err
	}
	if string(have) == want {
		return nil
	}
	tmp := filepath.Join(a.Dir, atomicfile.TempPrefix+string(art.Component))
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := os.Mkdir(tmp, 0o755); err != nil {
		return err
	}
	file := filepath.Join(tmp, string(art.Component))
	if art.Component == Containerd {
		file += ".tar.gz"
	}
	if err := install(ctx, a.Fetcher, file, want, art); err != nil {
		return err
	}
	if art.Component == Containerd {
		if err := unpack(file, tmp); err != nil {
			return fmt.Errorf("its archive: %w", err)
		}
		if err := os.Remove(file); err != nil {
			return err
		}
	}
	if err := atomicfile.Write(filepath.Join(tmp, sumFile), []byte(want), 0o644); err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.Rename(tmp, dir); err != nil {
		return err
	}
	return atomicfile.SyncDir(a.Dir)
}

// containerdFiles are what a node needs of containerd's archive.
var containerdFiles = []string{"containerd", shimName, "ctr"}

// unpack takes these files out of an archive whose sum was right.
func unpack(archive, dir string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	left := slices.Clone(containerdFiles)
	for r := tar.NewReader(z); len(left) > 0; {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("it has no bin/%s", left[0])
		} else if err != nil {
			return err
		}
		name, ok := strings.CutPrefix(h.Name, "bin/")
		i := slices.Index(left, name)
		if !ok || i < 0 || h.Typeflag != tar.TypeReg {
			continue
		}
		left = slices.Delete(left, i, i+1)
		if err := atomicfile.WriteFrom(filepath.Join(dir, name), 0o755, func(w io.Writer) error {
			_, err := io.CopyN(w, r, h.Size)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// switchRuntime restarts containerd as another version, or with another runc. What does not work is taken
// back: failed says why, and the caller saves st.
func (a *Agent) switchRuntime(ctx context.Context, st *state, p *runtimePlan) (failed string, err error) {
	if p == nil {
		return "", nil
	}
	if st.Attempt.Runtime == nil {
		st.Attempt.Runtime = &p.now
	}
	st.Pending = &pending{Component: Containerd, Runtime: &p.now}
	st.RuntimeChanged = new(a.Clock.Now())
	if err := a.saveState(st); err != nil {
		return "", err
	}
	log.FromContext(ctx).Info("another containerd or runc", "from", p.now.String(), "to", p.want.String())
	cause := a.useRuntime(ctx, p.want)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if cause != nil {
		failed = fmt.Sprintf("%s: %v", p.want, cause)
		if l := a.Runtime.Log(ctx); l != "" {
			failed += "; its log ends with: " + l
		}
		failed += "; " + a.restoreRuntime(ctx, st)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		st.Pending = nil
		return failed, nil
	}
	st.Pending = nil
	if err := a.saveState(st); err != nil {
		return "", err
	}
	a.prune(ctx, Containerd, p.now.Containerd)
	a.prune(ctx, Runc, p.now.Runc)
	return "", nil
}

// useRuntime starts containerd with these versions, and the kubelet again, and waits until both work.
func (a *Agent) useRuntime(ctx context.Context, v runtimeState) error {
	if err := a.putRuntime(ctx, v.runtimeVersions, v.Host); err != nil {
		return err
	}
	startCtx, cancel := context.WithTimeout(ctx, a.HealthTimeout) // the unit may have no limit
	defer cancel()
	if err := a.Systemd.Restart(startCtx, containerdUnit); err != nil {
		return err
	}
	if err := a.waitRuntime(ctx, v); err != nil {
		return err
	}
	return a.restartKubelet(ctx)
}

// putRuntime writes the links and the drop-in for these versions.
func (a *Agent) putRuntime(ctx context.Context, v runtimeVersions, h hostCommand) error {
	if v == (runtimeVersions{}) { // the drop-in first: it says what is installed
		if err := removeFile(a.dropinPath()); err != nil {
			return err
		}
		_ = os.Remove(filepath.Dir(a.dropinPath())) // there may be others in it
	}
	if err := errors.Join(a.linkContainerd(v.Containerd, h), a.link(Runc, v.Runc)); err != nil {
		return err
	}
	if v != (runtimeVersions{}) {
		if err := os.MkdirAll(filepath.Dir(a.dropinPath()), 0o755); err != nil {
			return err
		}
		if err := atomicfile.Write(a.dropinPath(), a.dropin(v, h), 0o644); err != nil {
			return err
		}
	}
	return a.Systemd.Reload(ctx)
}

// linkContainerd points the link at a version, "" for the host's own. Containerd notes for each pod the path of
// its shim, which is through our link, and loses the pod if nothing is there when it starts. So the link stays,
// and leads to a directory with the host's shim.
func (a *Agent) linkContainerd(version string, h hostCommand) error {
	if version != "" {
		return a.link(Containerd, version)
	}
	if _, err := os.Lstat(a.linkPath(Containerd)); errors.Is(err, os.ErrNotExist) {
		return nil // no pod can have it
	}
	shim := h.shim()
	if shim == "" {
		return a.link(Containerd, "")
	}
	dir := a.path(Containerd, edgev1.HostsOwn)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := symlink(shim, filepath.Join(dir, shimName)); err != nil {
		return err
	}
	return a.link(Containerd, edgev1.HostsOwn)
}

// shim finds the host's own as containerd does: in its PATH, or beside its binary.
func (h hostCommand) shim() string {
	for _, dir := range append(filepath.SplitList(h.Search), filepath.Dir(h.Path)) {
		path := filepath.Join(dir, shimName)
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
			return path
		}
	}
	return ""
}

// waitRuntime waits until containerd runs as these versions and starts a sandbox.
func (a *Agent) waitRuntime(ctx context.Context, v runtimeState) error {
	// A sandbox that does not start costs the host more than a question.
	return a.waitFor(ctx, containerdUnit, a.HealthTimeout, 30*time.Second, func() error { return a.runtimeWorks(ctx, v) })
}

func (a *Agent) runtimeWorks(ctx context.Context, v runtimeState) error {
	running, err := a.Runtime.Version(ctx)
	if err != nil {
		return err
	}
	if v.Containerd != "" && strings.TrimPrefix(running, "v") != v.Containerd {
		return hopeless{fmt.Errorf("containerd %s runs, not %s", running, v.Containerd)}
	}
	if v.runtimeVersions != (runtimeVersions{}) {
		u, err := a.Runtime.Unit(ctx)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(u.SearchPath, a.linkPath(Containerd)+":"+a.linkPath(Runc)+":") {
			return hopeless{fmt.Errorf("containerd runs with PATH=%s: something but the unit sets it", u.SearchPath)}
		}
	}
	return a.Runtime.Sandbox(ctx, v.Systemd)
}

// restoreRuntime puts back what st.Pending has, and returns a message that says how it went.
func (a *Agent) restoreRuntime(ctx context.Context, st *state) string {
	before := *st.Pending.Runtime
	now := a.installedRuntime()
	msg := before.String() + " were restored"
	var err error
	if p := st.Pending; p.Previous != "" {
		err = a.link(Kubelet, p.Previous)
	}
	if err = errors.Join(err, a.useRuntime(ctx, before)); err != nil {
		return msg + fmt.Sprintf(", and do not work either: %v", err)
	}
	if v, err := a.Runtime.Version(ctx); err == nil && majorMinor(v)[0] == 1 && majorMinor(now.Containerd)[0] == 2 {
		msg += "; what containerd " + now.Containerd + " had started is started again"
	}
	return msg
}

// resumeRuntime undoes a switch that an earlier process has not ended; it is made again when the target is
// read, unless that has happened too often.
func (a *Agent) resumeRuntime(ctx context.Context, st *state) error {
	restored := a.restoreRuntime(ctx, st)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	st.Pending = nil
	if st.Failure != nil { // it was fail that was interrupted
		if err := a.saveState(st); err != nil {
			return err
		}
		a.pruneFailed(ctx)
		return nil
	}
	if st.Attempt.Undone++; st.Attempt.Undone >= maxUndone {
		return a.fail(ctx, st, edgev1.ReasonRolledBack, fmt.Sprintf("the change of containerd was interrupted %d times; %s", maxUndone, restored))
	}
	return a.saveState(st)
}

// endIdleShims ends the shims that a change of containerd has left without a container: an older containerd
// does not find those of a newer one, and starts their containers again. It takes only those of pods.
func (a *Agent) endIdleShims(ctx context.Context, st *state) {
	now := a.Clock.Now()
	if a.Runtime == nil || st.RuntimeChanged == nil || now.Sub(*st.RuntimeChanged) > idleShims {
		return
	}
	shims, err := a.Runtime.Shims(ctx)
	if err != nil {
		log.FromContext(ctx).Info("cannot list the shims", "err", err)
		return
	}
	shims = slices.DeleteFunc(shims, func(s Shim) bool { return s.Namespace != criNamespace || s.Children > 0 })
	if len(shims) == 0 {
		a.idle = nil
		return
	}
	ready, err := a.Runtime.ReadySandboxes(ctx)
	if err != nil {
		log.FromContext(ctx).Info("cannot list the pods for their shims", "err", err)
		return
	}
	idle := map[ShimProcess]time.Time{}
	for _, s := range shims {
		if slices.Contains(ready, s.ID) {
			continue
		}
		since, ok := a.idle[s.ShimProcess]
		if !ok {
			since = now
		}
		idle[s.ShimProcess] = since
		if now.Sub(since) < idleFor {
			continue
		}
		log.FromContext(ctx).Info("ending a shim without a container", "sandbox", s.ID, "pid", s.PID)
		if err := a.Runtime.EndShim(ctx, s.ShimProcess, now.Sub(since) >= 5*idleFor); err != nil {
			log.FromContext(ctx).Info("shim left", "pid", s.PID, "err", err)
		}
	}
	a.idle = idle
}
