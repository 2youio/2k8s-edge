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
	// Failure is a failed target not yet reported on the Node.
	Failure *failure `json:"failure,omitempty"`
	// ConfigFailure is a kubelet config that is not tried again until it changes.
	ConfigFailure *configFailure `json:"configFailure,omitempty"`
}

type attempt struct {
	Target edgev1.Target   `json:"target"`
	Before edgev1.Versions `json:"before"`
}

type pending struct {
	Component Component `json:"component"`
	Previous  string    `json:"previous,omitempty"`
	// Digest is the pending config's.
	Digest string `json:"digest,omitempty"`
	// RolledBack is set when the previous 2k8s-kube-api was put back, with the reason.
	RolledBack bool   `json:"rolledBack,omitempty"`
	Message    string `json:"message,omitempty"`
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
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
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

// fetch puts a build's binary beside the installed ones, unless it is there already.
func (a *Agent) fetch(ctx context.Context, build string, art Artifact) error {
	want, err := a.Fetcher.Digest(ctx, build, art)
	if err != nil {
		return err
	}
	want = strings.ToLower(strings.TrimPrefix(want, "sha256:"))
	path := a.binary(art.Component, art.Version)
	if have, err := fileDigest(path); err == nil && have == want {
		return nil
	}
	r, err := a.Fetcher.Fetch(ctx, build, art)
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

func (a *Agent) linkPath(c Component) string { return filepath.Join(a.Dir, "bin", string(c)) }

// link points bin/<component> at a version, in one step.
func (a *Agent) link(c Component, version string) error {
	target := a.binary(c, version)
	if _, err := os.Stat(target); err != nil {
		return err
	}
	tmp := a.linkPath(c) + ".new"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Symlink(filepath.Base(target), tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, a.linkPath(c)); err != nil {
		return err
	}
	return syncDir(filepath.Join(a.Dir, "bin"))
}

// linked returns the version bin/<component> points at.
func (a *Agent) linked(c Component) (string, error) {
	t, err := os.Readlink(a.linkPath(c))
	if err != nil {
		return "", err
	}
	v, ok := strings.CutPrefix(filepath.Base(t), string(c)+"-")
	if !ok || v == "" {
		return "", fmt.Errorf("%s points at %s, not at %s-<version>", a.linkPath(c), t, c)
	}
	return v, nil
}

// prune removes a component's binaries but the linked and the kept versions, and what
// interrupted downloads left.
func (a *Agent) prune(ctx context.Context, c Component, keep ...string) {
	current, err := a.linked(c)
	if err != nil {
		return
	}
	keep = append(keep, current)
	files, _ := filepath.Glob(a.binary(c, "*"))
	temp, _ := filepath.Glob(filepath.Join(a.Dir, "bin", ".tmp-*"))
	for _, f := range append(files, temp...) {
		if slices.ContainsFunc(keep, func(v string) bool { return f == a.binary(c, v) }) {
			continue
		}
		if err := os.Remove(f); err != nil {
			log.FromContext(ctx).Info("old binary left", "file", f, "err", err)
		}
	}
}
