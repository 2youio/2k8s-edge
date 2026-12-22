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

	"sigs.k8s.io/controller-runtime/pkg/log"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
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
}

type attempt struct {
	Target edgev1.Target `json:"target"`
	// Kubelet is the version that ran before.
	Kubelet string `json:"kubelet"`
}

type pending struct {
	Component Component `json:"component"`
	Previous  string    `json:"previous,omitempty"`
	// RolledBack is why the previous 2k8s-kube-api was put back.
	RolledBack string `json:"rolledBack,omitempty"`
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
	return writeFile(a.statePath(), b, 0o600)
}

// writeFile replaces a file whole: a crash leaves the old or the new one.
func writeFile(path string, b []byte, mode os.FileMode) error {
	return writeFrom(path, mode, func(w io.Writer) error {
		_, err := w.Write(b)
		return err
	})
}

// writeFrom replaces a file with what fill writes, and leaves it alone when fill fails.
func writeFrom(path string, mode os.FileMode, fill func(io.Writer) error) error {
	err := replace(path, mode, fill)
	// Name the file, not the temporary one: a new message each time is a Node write each time.
	if e, ok := errors.AsType[*fs.PathError](err); ok {
		return fmt.Errorf("write %s: %w", path, e.Err)
	}
	if e, ok := errors.AsType[*os.LinkError](err); ok {
		return fmt.Errorf("write %s: %w", path, e.Err)
	}
	return err
}

const tempPrefix = ".tmp-"

func replace(path string, mode os.FileMode, fill func(io.Writer) error) error {
	f, err := os.CreateTemp(filepath.Dir(path), tempPrefix)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = fill(f)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// digestError is a binary that is not the build's.
type digestError struct{ msg string }

func (e digestError) Error() string { return e.msg }

// fetch puts a build's binary beside the installed ones, unless it is there already. One
// that is there was checked when fetched, or came with the node: it will do when the build's
// digest cannot be had.
func (a *Agent) fetch(ctx context.Context, build string, art Artifact) error {
	path := a.path(art.Component, art.Version)
	want, err := a.Fetcher.Digest(ctx, build, art)
	if err != nil {
		if _, serr := os.Stat(path); serr == nil && ctx.Err() == nil {
			return nil
		}
		return err
	}
	if have, err := fileDigest(path); err == nil && have == want {
		return nil
	}
	r, err := a.Fetcher.Fetch(ctx, art)
	if err != nil {
		return err
	}
	defer r.Close()
	return writeFrom(path, 0o755, func(w io.Writer) error {
		h := sha256.New()
		if _, err := io.Copy(io.MultiWriter(w, h), r); err != nil {
			return err
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != want {
			return digestError{fmt.Sprintf("%s %s: sha256 is %s, the build has %s", art.Component, art.Version, got, want)}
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
	if c == KubeletConfig {
		dir = "etc"
	}
	return filepath.Join(a.Dir, dir, string(c))
}

// path is where a version of a component is installed, beside its link.
func (a *Agent) path(c Component, version string) string { return a.linkPath(c) + "-" + version }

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
	tmp := link + ".new"
	if err := removeFile(tmp); err != nil {
		return err
	}
	if err := os.Symlink(filepath.Base(target), tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, link); err != nil {
		return err
	}
	return syncDir(filepath.Dir(link))
}

func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// linked returns the version a component's link points at; "" for a config not made yet.
func (a *Agent) linked(c Component) (string, error) {
	t, err := os.Readlink(a.linkPath(c))
	if c == KubeletConfig && errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	v, ok := strings.CutPrefix(filepath.Base(t), string(c)+"-")
	if !ok || v == "" {
		return "", fmt.Errorf("%s points at %s, not at %s-<version>", a.linkPath(c), t, c)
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
	files = slices.DeleteFunc(files, func(f string) bool { return f == a.path(c, current) || f == a.path(c, keep) })
	removeAll(ctx, append(files, tempFiles(filepath.Dir(a.linkPath(c)))...))
}

// tempFiles are what interrupted calls of replace left in a directory.
func tempFiles(dir string) []string {
	files, _ := filepath.Glob(filepath.Join(dir, tempPrefix+"*"))
	return files
}

func removeAll(ctx context.Context, files []string) {
	for _, f := range files {
		if err := os.RemoveAll(f); err != nil {
			log.FromContext(ctx).Info("old file left", "file", f, "err", err)
		}
	}
}
