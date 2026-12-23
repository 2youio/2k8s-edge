package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/atomicfile"
)

// HostFiles is what a release has for the host beside the binaries: the systemd units, and join.sh
// with its files, for a reset. They are in <Dir>/share, and the units in UnitsDir too.
const HostFiles Component = "share"

// UnitsDir is where join.sh installs the units.
const UnitsDir = "/etc/systemd/system"

// SwitchDir is the Agent's Switching: $run of deploy/kubeedge/convert.sh.
const SwitchDir = "/run/2k8s-edge-convert"

// filesRetry is when files that did not work are tried again, as a broken link looks the same. It
// doubles each time, as a try interrupts the node.
const filesRetry = 6 * time.Hour

// maxUndone is how often a change of the files may be interrupted before it is given up.
const maxUndone = 3

// filesFailure is a set of host files, or of settings, that did not work here.
type filesFailure struct {
	Digest string        `json:"digest"`
	At     time.Time     `json:"at"`
	Retry  time.Duration `json:"retry"`
	verdict
}

// waits reports whether it is too early for another try. A time in the future is a clock set back.
func (f *filesFailure) waits(digest string, now time.Time) bool {
	return f != nil && f.Digest == digest && !now.Before(f.At) && now.Before(f.At.Add(f.Retry))
}

// digestOf is the SHA-256 of files, whatever their order.
func digestOf(files map[string][]byte) string {
	h := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(h, "%s %d\n%s", name, len(files[name]), files[name])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func readFiles(from fs.FS) (map[string][]byte, error) {
	files := map[string][]byte{}
	names, err := fs.Glob(from, "*")
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if files[name], err = fs.ReadFile(from, name); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// applyFiles puts the files of this 2k8s-kube-api's release on the host. Units that have changed, or
// were edited, are replaced, and what they start is restarted; drop-ins stay.
func (a *Agent) applyFiles(ctx context.Context, n *corev1.Node, st *state) error {
	if a.Files == nil {
		return nil
	}
	files, err := readFiles(a.Files)
	if err != nil {
		return err
	}
	before, units := map[string][]byte{}, map[string][]byte{}
	for name, b := range files {
		if filepath.Ext(name) != ".service" {
			continue
		}
		path := a.unitPath(name)
		units[path] = b
		have, err := os.ReadFile(path)
		switch {
		case errors.Is(err, fs.ErrNotExist) && name != unit(Kubelet) && name != unit(KubeAPI):
			before[path] = nil
		case errors.Is(err, fs.ErrNotExist):
			return nil // not join.sh's host
		case err != nil:
			return err
		case !bytes.Equal(have, b):
			before[path] = have
		}
	}
	digest := digestOf(files)
	if len(before) == 0 {
		if st.FilesFailure != nil {
			st.FilesFailure = nil
			if err := a.saveState(st); err != nil {
				return err
			}
		}
		a.share(ctx, digest, files)
		return nil
	}
	if st.FilesFailure.waits(digest, a.Clock.Now()) {
		return nil
	}
	log.FromContext(ctx).Info("installing the systemd units of this release", "units", slices.Sorted(maps.Keys(before)))
	if err := a.change(ctx, st, HostFiles, digest, before, units); err != nil || a.restarting || st.FilesFailure != nil {
		return err
	}
	a.share(ctx, digest, files)
	return nil
}

// change replaces files of the host by those in now, and restarts what reads them. before has what they
// were, nil for one that was not there.
func (a *Agent) change(ctx context.Context, st *state, c Component, digest string, before, now map[string][]byte) error {
	st.Pending = &pending{Component: c, Files: digest, Before: before}
	if err := a.saveState(st); err != nil {
		return err
	}
	failed, err := a.install(ctx, st, now)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case a.restarting:
		return nil
	case err != nil:
		return errors.Join(err, a.endFiles(ctx, st, drop, ""))
	case failed != "":
		return a.endFiles(ctx, st, giveUp, failed)
	}
	return a.endFiles(ctx, st, keep, "")
}

// install writes the pending files and restarts what reads them. 2k8s-kube-api may not start
// with them, whatever starts it, so this binary is set to undo it from a timer first. failed says why
// they do not work; an error says nothing about them.
func (a *Agent) install(ctx context.Context, st *state, files map[string][]byte) (failed string, err error) {
	if err := a.rollbackLater(ctx); err != nil {
		return "", err
	}
	for path := range st.Pending.Before {
		if err := writeHostFile(path, files[path]); err != nil {
			return "", err
		}
	}
	if err := a.reload(ctx, st.Pending); err != nil {
		return "", err
	}
	// From the first restart on each error counts as a failure: a next try would restart it again.
	if a.changes(st.Pending, Kubelet) {
		err := a.Systemd.Restart(ctx, unit(Kubelet))
		if err == nil {
			err = a.rollbackLater(ctx) // the restart may have taken long
		}
		if err == nil {
			err = a.waitHealthy(ctx, Kubelet, a.HealthTimeout*9/10) // less than the timer
		}
		if err != nil {
			return fmt.Sprintf("kubelet: %v", err), nil
		}
	}
	if !a.changes(st.Pending, KubeAPI) {
		return "", nil
	}
	if err := a.rollbackLater(ctx); err != nil {
		return err.Error(), nil
	}
	if going, err := a.judgeNext(ctx, st); err != nil {
		return err.Error(), nil
	} else if !going {
		return "", nil
	}
	if err := a.Systemd.RestartSoon(ctx, unit(KubeAPI)); err != nil {
		return err.Error(), nil
	}
	a.restarting = true
	return "", nil
}

// judgeNext notes that the next start is to judge the files, unless the rollback timer has undone them.
func (a *Agent) judgeNext(ctx context.Context, st *state) (going bool, err error) {
	unlock, err := a.lockState(ctx, st)
	if err != nil {
		return false, err
	}
	defer unlock()
	if p := st.Pending; p == nil || !p.ofFiles() || p.RolledBack != "" {
		return false, nil
	}
	st.Pending.Judge = true
	return true, a.saveState(st)
}

// resumeFiles ends a change of the host's files that an earlier process left. If that was to end in
// this one's start, it is judged; else it is undone, to be made again.
func (a *Agent) resumeFiles(ctx context.Context, st *state) error {
	if p := st.Pending; !p.Judge || p.RolledBack != "" {
		return a.endFiles(ctx, st, undo, "")
	}
	// Less than the rollback timer, which started earlier and does not know the cause.
	err := a.waitHealthy(ctx, KubeAPI, a.HealthTimeout*9/10)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return a.endFiles(ctx, st, giveUp, "2k8s-kube-api: "+err.Error())
	}
	return a.endFiles(ctx, st, keep, "")
}

// How a change of the host's files ends.
type filesEnd int

const (
	keep   filesEnd = iota
	drop            // undo it, before anything was restarted, and make it again
	undo            // and make it again
	giveUp          // and undo it
)

// endFiles ends the pending change of the host's files; one that was given up before stays so. The
// agent and the rollback timer may both come here: the second one finds it done.
func (a *Agent) endFiles(ctx context.Context, st *state, end filesEnd, cause string) error {
	unlock, err := a.lockState(ctx, st)
	if err != nil {
		return err
	}
	defer unlock()
	return a.endFilesLocked(ctx, st, end, cause)
}

func (a *Agent) endFilesLocked(ctx context.Context, st *state, end filesEnd, cause string) error {
	p := st.Pending
	if p == nil || !p.ofFiles() {
		return nil
	}
	if p.RolledBack != "" {
		end = giveUp
	} else if end == undo {
		if st.FilesUndone++; st.FilesUndone == maxUndone { // they may be what ends the agent
			end, cause = giveUp, "2k8s-kube-api ended each time while they were installed"
		}
	}
	if end == keep || end == giveUp {
		st.FilesUndone = 0
	}
	if end == giveUp && p.RolledBack == "" {
		p.RolledBack = cause
		if err := a.saveState(st); err != nil {
			return err
		}
	}
	if end != keep {
		if err := a.restoreFiles(ctx, p, end != drop); err != nil {
			return err
		}
	}
	// A late timer would undo the next change.
	if err := a.Systemd.Cancel(ctx, RollbackTimer); err != nil {
		if end == keep {
			return err
		}
		log.FromContext(ctx).Error(err, "cancel the rollback timer")
	}
	if end == giveUp {
		return a.giveUpFiles(ctx, st)
	}
	st.Pending = nil
	if err := a.saveState(st); err != nil {
		return err
	}
	if end == undo && a.changes(p, KubeAPI) { // this process may run with the new one
		if err := a.Systemd.RestartSoon(ctx, unit(KubeAPI)); err != nil {
			return err
		}
		a.restarting = true
	}
	return nil
}

// giveUpFiles ends a change once the files of before are back. With a release's units its 2k8s-kube-api
// goes too, if there is one of before: a release is installed whole or not at all.
func (a *Agent) giveUpFiles(ctx context.Context, st *state) error {
	p := st.Pending
	failure, what, reason := &st.FilesFailure, "the systemd units of its release do", edgev1.ReasonRolledBack
	if p.Component == NodeSettings {
		failure, what, reason = &st.SettingsFailure, "the cluster's settings do", edgev1.ReasonConfigRolledBack
	}
	msg := fmt.Sprintf("%s not work: %s; the previous ones were restored", what, p.RolledBack)
	if p.Component == HostFiles {
		previous, err := a.previousSelf(st)
		if err != nil {
			return err
		}
		if previous != "" {
			// The previous release may not know of these files, but it ends a rollback of its own kind.
			msg = fmt.Sprintf("%s %s: %s", KubeAPI, st.Attempt.Target.KubeAPI, msg)
			st.Pending = &pending{Component: KubeAPI, Previous: previous, RolledBack: msg}
			if err := a.saveState(st); err != nil { // before the link: the previous one is to find it
				return err
			}
			return a.rollbackSelf(ctx, st, msg)
		}
	}
	if a.changes(p, KubeAPI) { // it may run with the new ones
		if err := a.Systemd.RestartSoon(ctx, unit(KubeAPI)); err != nil {
			return err
		}
		a.restarting = true
	}
	retry := filesRetry
	if f := *failure; f != nil && f.Digest == p.Files {
		retry = 2 * f.Retry
	}
	*failure = &filesFailure{p.Files, a.Clock.Now(), retry, verdict{reason, msg}}
	st.Pending = nil
	return a.saveState(st)
}

// lockState keeps the agent and a rollback apart, and reads the state again into st. The kernel drops
// the lock with the process.
func (a *Agent) lockState(ctx context.Context, st *state) (unlock func(), err error) {
	f, err := os.OpenFile(a.statePath()+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			break
		}
		select { // the holder may wait for systemd, which may wait for this process to end
		case <-ctx.Done():
			return nil, errors.Join(ctx.Err(), f.Close())
		case <-time.After(100 * time.Millisecond):
		}
	}
	var now *state
	if err == nil {
		now, err = a.loadState()
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("lock the state: %w", err), f.Close())
	}
	*st = *now
	return func() { f.Close() }, nil
}

// previousSelf is the 2k8s-kube-api that the target being installed has replaced, "" for none.
func (a *Agent) previousSelf(st *state) (string, error) {
	if st.Attempt == nil || st.Attempt.KubeAPI == "" {
		return "", nil
	}
	now, err := a.linked(KubeAPI) // a rollback can come from another version's binary
	if err != nil || now != st.Attempt.Target.KubeAPI {
		return "", err
	}
	if _, err := os.Stat(a.path(KubeAPI, st.Attempt.KubeAPI)); err != nil {
		return "", nil
	}
	return st.Attempt.KubeAPI, nil
}

func (a *Agent) unitPath(name string) string { return filepath.Join(a.UnitsDir, name) }

// ofFiles reports whether the change is one of the host's files.
func (p *pending) ofFiles() bool { return p.Files != "" }

// reload has systemd read changed units. It reads an EnvironmentFile at each start.
func (a *Agent) reload(ctx context.Context, p *pending) error {
	if p.Component == NodeSettings {
		return nil
	}
	return a.Systemd.Reload(ctx)
}

// changes reports whether a component must restart for the pending files. Of the settings the kubelet
// reads only the CA of its clients, and that by itself.
func (a *Agent) changes(p *pending, c Component) bool {
	if p.Component == NodeSettings {
		return c == KubeAPI
	}
	_, ok := p.Before[a.unitPath(unit(c))]
	return ok
}

// writeHostFile keeps the mode of a file that is there: node.env may have a proxy's password.
func writeHostFile(path string, b []byte) error {
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	return atomicfile.Write(path, b, mode)
}

// restoreFiles puts files back as they were, nil for one that was not there, and with restart also the
// kubelet.
func (a *Agent) restoreFiles(ctx context.Context, p *pending, restart bool) error {
	for path, before := range p.Before {
		// Where nothing can be written nothing was, and that is no error here.
		have, err := os.ReadFile(path)
		switch {
		case before == nil && errors.Is(err, fs.ErrNotExist), before != nil && err == nil && bytes.Equal(have, before):
			continue
		case before == nil:
			err = removeFile(path)
		default:
			err = writeHostFile(path, before)
		}
		if err != nil {
			return err
		}
	}
	if err := a.reload(ctx, p); err != nil {
		if restart || ctx.Err() != nil {
			return err
		}
		log.FromContext(ctx).Error(err, "the files of before are back")
	}
	if restart && a.changes(p, Kubelet) {
		if err := a.Systemd.Restart(ctx, unit(Kubelet)); err != nil {
			log.FromContext(ctx).Error(err, "restart with the unit of before")
		}
	}
	return ctx.Err()
}

// share keeps the release's files on the host: join.sh is needed for a reset, and for nothing before.
func (a *Agent) share(ctx context.Context, digest string, files map[string][]byte) {
	now, err := a.linked(HostFiles)
	if err == nil && now == digest {
		return
	}
	if err == nil {
		err = a.writeVersion(HostFiles, digest, files)
	}
	if err == nil {
		err = a.link(HostFiles, digest)
	}
	if err != nil {
		log.FromContext(ctx).Error(err, "the release's files are not on the host, for a reset")
		return
	}
	a.prune(ctx, HostFiles, "")
}

// overridden names the drop-ins that replace the command of a unit, with the release's flags.
func (a *Agent) overridden() string {
	var found []string
	for _, c := range []Component{Kubelet, KubeAPI} {
		files, _ := filepath.Glob(a.unitPath(unit(c)) + ".d/*.conf")
		for _, f := range files {
			b, _ := os.ReadFile(f)
			for line := range strings.Lines(string(b)) {
				if strings.HasPrefix(strings.TrimSpace(line), "ExecStart=") {
					found = append(found, f)
					break
				}
			}
		}
	}
	if len(found) == 0 {
		return ""
	}
	return "; the flags of a release do not count, as these have their own ExecStart=: " + strings.Join(found, ", ")
}
