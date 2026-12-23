package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/atomicfile"
)

// state is what the agent must remember through its own restart.
type state struct {
	// Attempt is the target being installed and what ran before it.
	Attempt *attempt `json:"attempt,omitempty"`
	// Pending is a switch not yet known to be healthy.
	Pending *pending `json:"pending,omitempty"`
	// Failure is the last target that failed; it is not tried again.
	Failure *failure `json:"failure,omitempty"`
	// ConfigFailure is a kubelet config that is not tried again until it changes.
	ConfigFailure *configFailure `json:"configFailure,omitempty"`
	// FilesFailure is a release's files that did not work.
	FilesFailure *filesFailure `json:"filesFailure,omitempty"`
	// SettingsFailure is the same of the cluster's settings.
	SettingsFailure *filesFailure `json:"settingsFailure,omitempty"`
	// FilesUndone counts the interrupted changes of the host's files since the last one that ended.
	FilesUndone int `json:"filesUndone,omitempty"`
	// RuntimeChanged is when containerd was last replaced: shims may be left without a container.
	RuntimeChanged *time.Time `json:"runtimeChanged,omitempty"`
}

type attempt struct {
	Target edgev1.Target `json:"target"`
	// Kubelet is the version that ran before.
	Kubelet string `json:"kubelet"`
	// Runtime is the same, once another was tried, and Undone how often a power cut or the like ended that.
	Runtime *runtimeState `json:"runtime,omitempty"`
	Undone  int           `json:"undone,omitempty"`
	// KubeAPI is the same, once the target's has taken over.
	KubeAPI string `json:"kubeApi,omitempty"`
}

type pending struct {
	Component Component `json:"component"`
	Previous  string    `json:"previous,omitempty"`
	// RolledBack is why the previous 2k8s-kube-api, or the previous files, were put back.
	RolledBack string `json:"rolledBack,omitempty"`
	// Files is the digest of a set of HostFiles or NodeSettings, and Before what the files that it changes
	// were, by path, null for one that was not there. Judge is true once all is done but the agent's
	// restart, and its next start is to see whether they work.
	Files  string            `json:"files,omitempty"`
	Before map[string][]byte `json:"before,omitempty"`
	Judge  bool              `json:"judge,omitempty"`
	// Runtime is the containerd and runc of before, with the Component Containerd. The kubelet of before
	// is in Previous if it goes back too.
	Runtime *runtimeState `json:"runtime,omitempty"`
}

type failure struct {
	Target edgev1.Target `json:"target"`
	verdict
}

func (a *Agent) statePath() string { return filepath.Join(a.Dir, "agent-state.json") }

func (a *Agent) loadState() (*state, error) {
	var st state
	b, err := os.ReadFile(a.statePath())
	if errors.Is(err, fs.ErrNotExist) {
		return &st, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("%s: %w", a.statePath(), err)
	}
	return &st, nil
}

func (a *Agent) saveState(st *state) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := atomicfile.Write(a.statePath(), b, 0o600); err != nil {
		return err
	}
	if a.saved != nil {
		a.saved()
	}
	return nil
}

// final is why a target will not do on this host: it is not tried again. Nothing was stopped.
type final struct {
	reason string // of the condition
	error
}

// fetch puts a build's binary beside the installed ones, unless it is there already. One
// that is there was checked when fetched, or came with the node: it will do when the build's
// digest cannot be had.
func (a *Agent) fetch(ctx context.Context, build string, art Artifact) error {
	if art.Component == Containerd || art.Component == Runc {
		return a.fetchRuntime(ctx, build, art)
	}
	path := a.path(art.Component, art.Version)
	want, err := a.Fetcher.Digest(ctx, build, art)
	if err != nil {
		if _, serr := os.Stat(path); serr == nil && ctx.Err() == nil {
			return nil
		}
		return err
	}
	return install(ctx, a.Fetcher, path, want, art)
}

// install makes path the binary with the digest want, unless it is that already.
func install(ctx context.Context, f Fetcher, path, want string, art Artifact) error {
	if have, err := fileDigest(path); err == nil && have == want {
		return nil
	}
	r, err := f.Fetch(ctx, art)
	if err != nil {
		return err
	}
	defer r.Close()
	return atomicfile.WriteFrom(path, 0o755, func(w io.Writer) error {
		h := sha256.New()
		if _, err := io.Copy(io.MultiWriter(w, h), r); err != nil {
			return err
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != want {
			return final{edgev1.ReasonDigestMismatch, fmt.Errorf("%s %s: sha256 is %s, the build has %s", art.Component, art.Version, got, want)}
		}
		return nil
	})
}

func fileDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// linkPath is the link to the current version of a component: bin/kubelet, etc/kubelet-config.
func (a *Agent) linkPath(c Component) string {
	dir := "bin"
	switch c {
	case KubeletConfig:
		dir = "etc"
	case HostFiles, Containerd, Runc:
		dir = ""
	}
	return filepath.Join(a.Dir, dir, string(c))
}

// KubeletConfigFile is the kubelet's config file as last applied, with the agent's directory dir.
func KubeletConfigFile(dir string) string {
	return filepath.Join((&Agent{Dir: dir}).linkPath(KubeletConfig), configFile)
}

// path is where a version of a component is installed, beside its link.
func (a *Agent) path(c Component, version string) string { return a.linkPath(c) + "-" + version }

// writeVersion writes the files of a version that is a directory; scripts can be run.
func (a *Agent) writeVersion(c Component, version string, files map[string][]byte) error {
	dir := a.path(c, version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for name, b := range files {
		mode := os.FileMode(0o644)
		if filepath.Ext(name) == ".sh" {
			mode = 0o755
		}
		if err := atomicfile.Write(filepath.Join(dir, name), b, mode); err != nil {
			return err
		}
	}
	return nil
}

// link points a component's link at a version, in one step; "" removes the link.
func (a *Agent) link(c Component, version string) error {
	link := a.linkPath(c)
	if version == "" {
		return removeFile(link)
	}
	target := a.path(c, version)
	if _, err := os.Stat(target); err != nil {
		return err
	}
	return symlink(filepath.Base(target), link)
}

// symlink makes a link, or changes it in one step.
func symlink(target, link string) error {
	tmp := link + ".new"
	if err := removeFile(tmp); err != nil {
		return err
	}
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, link); err != nil {
		return err
	}
	return atomicfile.SyncDir(filepath.Dir(link))
}

func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// linked returns the version a component's link points at; "" for the host's own and for one that has none yet,
// but not for a binary of the node.
func (a *Agent) linked(c Component) (string, error) {
	t, err := os.Readlink(a.linkPath(c))
	if c != Kubelet && c != KubeAPI && errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	v, ok := strings.CutPrefix(filepath.Base(t), string(c)+"-")
	if !ok || v == "" {
		return "", fmt.Errorf("%s points at %s, not at %s-<version>", a.linkPath(c), t, c)
	}
	if v == edgev1.HostsOwn { // see linkContainerd
		return "", nil
	}
	return v, nil
}

// prune removes a component's versions but the linked and the kept one, "" for none, and
// what interrupted downloads left.
func (a *Agent) prune(ctx context.Context, c Component, keep string) {
	current, err := a.linked(c)
	if err != nil {
		return
	}
	files, _ := filepath.Glob(a.path(c, "*"))
	files = slices.DeleteFunc(files, func(f string) bool {
		return f == a.path(c, current) || f == a.path(c, keep) || f == a.path(c, edgev1.HostsOwn)
	})
	removeAll(ctx, append(files, tempFiles(filepath.Dir(a.linkPath(c)))...))
}

// removeTemp removes what a killed process left where the agent writes, some of it with a proxy's password.
func (a *Agent) removeTemp(ctx context.Context) {
	unlock, err := a.lockState(ctx, &state{}) // a rollback may be writing
	if err != nil {
		log.FromContext(ctx).Info("temporary files left", "err", err)
		return
	}
	defer unlock()
	for _, path := range []string{a.linkPath(Kubelet), a.envPath(), a.CAs.Hub, a.CAs.Cluster, a.CAs.Client} {
		if path != "" {
			removeAll(ctx, tempFiles(filepath.Dir(path)))
		}
	}
}

// tempFiles are what interrupted writes left in a directory.
func tempFiles(dir string) []string {
	files, _ := filepath.Glob(filepath.Join(dir, atomicfile.TempPrefix+"*"))
	return files
}

func removeAll(ctx context.Context, files []string) {
	for _, f := range files {
		if err := os.RemoveAll(f); err != nil {
			log.FromContext(ctx).Info("old file left", "file", f, "err", err)
		}
	}
}
