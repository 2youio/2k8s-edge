// Package agent is the node agent of 2k8s-kube-api: it installs the kubelet and
// 2k8s-kube-api versions its Node names, applies the cluster's kubelet config, rolls back
// what does not become healthy, and reports on the Node.
package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// Component is what the agent installs in versions; it is also the name of its link.
type Component string

// The components: two binaries of a build, the kubelet's rendered config, and what replaces the host's own
// containerd and runc.
const (
	Kubelet       Component = "kubelet"
	KubeAPI       Component = "2k8s-kube-api"
	KubeletConfig Component = "kubelet-config"
	Containerd    Component = "containerd"
	Runc          Component = "runc"
)

// RollbackCommand is the 2k8s-kube-api subcommand that must call Agent.RollbackSelf, with
// the Agent's Dir in the flag DirFlag.
const (
	RollbackCommand = "rollback"
	DirFlag         = "agent-dir"
)

// RollbackTimer is the systemd timer of a switch of 2k8s-kube-api.
const RollbackTimer = "2k8s-kube-api-rollback"

// Artifact is a binary of a build.
type Artifact struct {
	Component Component
	Version   string
}

// Fetcher finds the build's artefacts.
type Fetcher interface {
	// Digest returns the SHA-256 the build gives for the artifact, in lower-case hex.
	Digest(ctx context.Context, build string, a Artifact) (string, error)
	Fetch(ctx context.Context, a Artifact) (io.ReadCloser, error)
}

// Systemd is what the agent needs of systemd.
type Systemd interface {
	// Restart restarts a unit and returns once the old process is gone and the new one started.
	Restart(ctx context.Context, unit string) error
	// RestartSoon asks for a restart and returns at once: the agent uses it on itself.
	RestartSoon(ctx context.Context, unit string) error
	// Failed reports whether systemd has given up starting the unit.
	Failed(ctx context.Context, unit string) (bool, error)
	// RunAfter runs a command after a delay in a timer that outlives the agent.
	RunAfter(ctx context.Context, name string, after time.Duration, argv ...string) error
	// Reload has systemd read its units again.
	Reload(ctx context.Context) error
	// Cancel drops a RunAfter timer; one that does not exist is not an error.
	Cancel(ctx context.Context, name string) error
}

// Health checks a running component; nil means healthy.
type Health interface {
	Healthy(ctx context.Context, c Component) error
}

// Agent keeps one node at its target versions and config. Not safe for concurrent use.
type Agent struct {
	// Client must read from the apiserver, not from a cache: a stale target would be retried.
	Client   client.Client
	NodeName string
	// Version is the version of the running 2k8s-kube-api.
	Version string
	// Dir holds bin/ and etc/, with a link to the current version of each Component, and
	// the agent's state.
	Dir string
	// Files are the HostFiles of this version, and UnitsDir where the units among them belong; nil
	// leaves the host's alone.
	Files    fs.FS
	UnitsDir string
	// Switching is a directory that is there while deploy/kubeedge/convert.sh switches the host. The
	// agent starts nothing then: the script looks whether the units keep running.
	Switching string
	// Try checks settings of the cluster beside the tunnel that is there; nil leaves the host's alone.
	Try func(context.Context, Settings) error
	CAs CAFiles
	// Runtime is the host's containerd; nil leaves it alone.
	Runtime ContainerRuntime

	Fetcher Fetcher
	Systemd Systemd
	Health  Health
	Clock   clock.Clock
	// HealthTimeout is how long a new binary or config may take to be healthy.
	HealthTimeout, HealthPoll time.Duration
	// FetchTimeout is how long the downloads of one pass may take; nothing else happens meanwhile.
	FetchTimeout time.Duration
	// Interval is how often Run looks again without a wake-up.
	Interval time.Duration

	// restarting is set once the agent has asked systemd to restart it.
	restarting bool
	cas        *publishedCAs
	// idle has since when shims had no container, by process.
	idle map[ShimProcess]time.Time
	// saved is for tests, called when the state was written.
	saved func()
}

// Defaults of the Agent's times. Interval plus a restart stays within 5 minutes, and
// FetchTimeout within the time that upgrade-node.sh gives a node.
const (
	DefaultHealthTimeout = 5 * time.Minute
	DefaultHealthPoll    = 2 * time.Second
	DefaultFetchTimeout  = 15 * time.Minute
	DefaultInterval      = 2 * time.Minute
	// switchInterval is how often it looks whether a switch has ended.
	switchInterval = 5 * time.Second
)

// Run reconciles at the start, on each wake-up and every Interval, until ctx ends.
func (a *Agent) Run(ctx context.Context, wake <-chan struct{}) error {
	a.removeTemp(ctx)
	for {
		if err := a.Reconcile(ctx); err != nil && ctx.Err() == nil {
			log.FromContext(ctx).Error(errors.New(brief(err.Error(), 4000)), "node agent")
		}
		again := a.Interval
		if a.switching() {
			again = switchInterval
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		case <-a.Clock.After(wait.Jitter(again, 0.2)): // nodes that started together spread out
		}
	}
}

func (a *Agent) switching() bool {
	_, err := os.Stat(a.Switching)
	return err == nil
}

// verdict is why the EdgeSoftwareCurrent condition is not True.
type verdict struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// Reconcile finishes what an earlier process left, then applies the Node's target
// versions and the kubelet config, and reports.
func (a *Agent) Reconcile(ctx context.Context) error {
	if a.restarting {
		return nil
	}
	st, err := a.loadState()
	if err == nil && st.Pending != nil { // also without the tunnel: a rollback needs no API
		err = a.resume(ctx, st)
	}
	if err != nil || a.restarting || st.Pending != nil { // the last: a rollback has gone on from there
		return a.reportError(ctx, err)
	}
	if a.switching() {
		return nil
	}
	a.endIdleShims(ctx, st)
	var n corev1.Node
	if err := a.Client.Get(ctx, client.ObjectKey{Name: a.NodeName}, &n); err != nil {
		return err
	}
	filesErr := a.applyFiles(ctx, &n, st)
	if a.restarting || st.Pending != nil {
		return a.reportError(ctx, filesErr)
	}
	// Before the versions, which may need them, and also without the files: they are the way to the hub.
	settings, setting, setErr := a.applySettings(ctx, &n, st)
	if a.restarting || st.Pending != nil {
		return a.reportError(ctx, errors.Join(filesErr, setErr))
	}
	if filesErr != nil {
		if !a.replaces(&n) { // the versions are not reported without the files
			if setting != nil {
				setErr = errors.New(setting.Message)
			}
			return a.reportError(ctx, errors.Join(filesErr, setErr, a.applyConfig(ctx, &n, st)))
		}
		log.FromContext(ctx).Error(filesErr, "the systemd units of this release")
	}
	if setErr != nil {
		setting = &verdict{edgev1.ReasonInstallFailed, fmt.Sprintf("settings of the cluster: %v", setErr)}
	}
	problem, err := a.applyVersions(ctx, &n, st)
	if err != nil || a.restarting {
		return a.reportError(ctx, errors.Join(err, setErr))
	}
	problem = cmp.Or(problem, setting)
	var cfgErr error
	if st.Pending == nil { // else a switch hit an error: the next pass undoes it first
		cfgErr = a.applyConfig(ctx, &n, st)
	}
	if cfgErr != nil && problem == nil {
		problem = &verdict{edgev1.ReasonInstallFailed, fmt.Sprintf("kubelet config: %v", cfgErr)}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return errors.Join(setErr, cfgErr, a.report(ctx, &n, st, settings, problem))
}

// replaces reports whether the Node's target has another 2k8s-kube-api, which may do better than this.
func (a *Agent) replaces(n *corev1.Node) bool {
	target, err := parseTarget(n.Annotations[edgev1.AnnotationTargetVersion])
	return err == nil && target.KubeAPI != a.Version
}

// reportError shows on the Node, when it can be reached, an error that ended a pass before
// its report. It returns err.
func (a *Agent) reportError(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil {
		return err
	}
	var n corev1.Node
	if a.Client.Get(ctx, client.ObjectKey{Name: a.NodeName}, &n) != nil {
		return err
	}
	return errors.Join(err, a.setCondition(ctx, &n, corev1.ConditionFalse, edgev1.ReasonInstallFailed, err.Error()))
}

// versionPattern is what versions, and the files named after them, are made of.
const versionPattern = `[A-Za-z0-9][A-Za-z0-9._+-]*`

var versionRE = regexp.MustCompile(`^` + versionPattern + `$`)

// applyVersions installs the Node's target, kubelet first, then the agent itself. It
// returns a verdict for a problem that the next pass retries; a target that failed for
// good goes to st.Failure.
func (a *Agent) applyVersions(ctx context.Context, n *corev1.Node, st *state) (*verdict, error) {
	raw, ok := n.Annotations[edgev1.AnnotationTargetVersion]
	if !ok {
		return nil, nil
	}
	target, err := parseTarget(raw)
	if err != nil {
		return &verdict{edgev1.ReasonInstallFailed, err.Error()}, nil
	}
	if st.Failure != nil && st.Failure.Target == target {
		return nil, nil
	}
	running, err := a.Running()
	if err != nil {
		return &verdict{edgev1.ReasonInstallFailed, err.Error()}, nil
	}
	current := running.Has(target.Versions)
	// A failure is reported until the next attempt; the way back, with no upgrade, is none.
	if st.Attempt != nil && current || st.Failure != nil && (!current || target.Upgrade != "") {
		st.Failure = nil
		if current {
			st.Attempt = nil
		}
		if err := a.saveState(st); err != nil {
			return nil, err
		}
	}
	if current {
		return nil, nil
	}

	if st.Attempt == nil || st.Attempt.Target != target {
		st.Attempt = &attempt{Target: target, Kubelet: running.Kubelet}
	}
	runtime, err := a.planRuntime(ctx, target)
	if err != nil {
		return a.endAttempt(ctx, st, edgev1.ReasonInstallFailed, err)
	}
	if c := nodes.Condition(n, edgev1.ConditionEdgeSoftwareCurrent); c == nil || c.Reason != edgev1.ReasonFetchFailed {
		if err := a.setCondition(ctx, n, corev1.ConditionFalse, edgev1.ReasonInstalling,
			"installing "+describe(target.Versions, runtime)); err != nil {
			return nil, err
		}
	}
	// Every binary is fetched and checked before any is installed.
	artifacts := runtime.artifacts()
	if target.Kubelet != running.Kubelet {
		artifacts = append(artifacts, Artifact{Kubelet, target.Kubelet})
	}
	if target.KubeAPI != running.KubeAPI {
		artifacts = append(artifacts, Artifact{KubeAPI, target.KubeAPI})
	}
	fetchCtx, cancel := context.WithTimeoutCause(ctx, a.FetchTimeout, fmt.Errorf("not downloaded within %s", a.FetchTimeout))
	defer cancel()
	for _, art := range artifacts {
		if err := a.fetch(fetchCtx, target.Build, art); err != nil {
			return a.endAttempt(ctx, st, edgev1.ReasonFetchFailed, fmt.Errorf("%s %s: %w", art.Component, art.Version, err))
		}
	}
	if err := a.checkRuntime(fetchCtx, runtime); err != nil {
		return a.endAttempt(ctx, st, edgev1.ReasonFetchFailed, err)
	}
	// The downloads took time: the upgrade may have been given up.
	var now corev1.Node
	if err := a.Client.Get(ctx, client.ObjectKeyFromObject(n), &now); err != nil {
		return &verdict{edgev1.ReasonInstalling, fmt.Sprintf("downloaded; the target is to be read again: %v", err)}, ctx.Err()
	}
	if now.Annotations[edgev1.AnnotationTargetVersion] != raw {
		return &verdict{edgev1.ReasonInstalling, "the target changed during the download"}, nil
	}
	failed, err := a.switchRuntime(ctx, st, runtime)
	if err == nil && failed == "" && target.Kubelet != running.Kubelet {
		failed, err = a.switchKubelet(ctx, st, Kubelet, target.Kubelet)
	}
	if err == nil && failed == "" && target.KubeAPI != running.KubeAPI {
		err = a.switchSelf(ctx, st, target.KubeAPI)
	}
	switch {
	case err != nil:
		return &verdict{edgev1.ReasonInstallFailed, err.Error()}, ctx.Err()
	case failed != "":
		return nil, a.fail(ctx, st, edgev1.ReasonRolledBack, failed)
	}
	return nil, nil
}

// describe names what an attempt installs, the host's own containerd and runc too.
func describe(v edgev1.Versions, p *runtimePlan) string {
	if p == nil {
		return v.String()
	}
	return edgev1.Versions{Kubelet: v.Kubelet, KubeAPI: v.KubeAPI}.String() + ", " + p.want.String()
}

// endAttempt ends an attempt with an error that is final; another is the next pass's to try again.
func (a *Agent) endAttempt(ctx context.Context, st *state, reason string, err error) (*verdict, error) {
	if f, ok := errors.AsType[final](err); ok {
		return nil, a.fail(ctx, st, f.reason, f.Error())
	}
	return &verdict{reason, err.Error()}, ctx.Err()
}

// switchKubelet restarts the kubelet with another version of its binary or config. One
// that does not become healthy is rolled back: failed says why, and the caller saves st.
func (a *Agent) switchKubelet(ctx context.Context, st *state, c Component, to string) (failed string, err error) {
	from, err := a.linked(c)
	if err != nil {
		return "", err
	}
	st.Pending = &pending{Component: c, Previous: from}
	if err := a.saveState(st); err != nil {
		return "", err
	}
	if err := a.link(c, to); err != nil {
		return "", err
	}
	cause := a.restartKubelet(ctx)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if cause != nil {
		restored, err := a.restore(ctx, c, from)
		if err != nil {
			return "", err
		}
		st.Pending = nil
		return fmt.Sprintf("%s %s: %v; %s", c, to, cause, restored), nil
	}
	st.Pending = nil
	if err := a.saveState(st); err != nil {
		return "", err
	}
	a.prune(ctx, c, from)
	return "", nil
}

// restore restarts the kubelet with an earlier version of its binary or config, and
// returns a message that says how it went.
func (a *Agent) restore(ctx context.Context, c Component, version string) (string, error) {
	if err := a.link(c, version); err != nil {
		return "", err
	}
	msg := fmt.Sprintf("the previous %s was restored", c)
	if err := a.restartKubelet(ctx); err != nil {
		msg += fmt.Sprintf(", and is not healthy either: %v", err)
	}
	return msg, ctx.Err()
}

func (a *Agent) restartKubelet(ctx context.Context) error {
	if err := a.Systemd.Restart(ctx, unit(Kubelet)); err != nil {
		return err
	}
	return a.waitHealthy(ctx, Kubelet, a.HealthTimeout)
}

// switchSelf restarts into another 2k8s-kube-api. The previous binary is set to roll it
// back from a timer, as a new one that cannot start cannot do it.
func (a *Agent) switchSelf(ctx context.Context, st *state, to string) error {
	if _, err := os.Stat(a.path(KubeAPI, a.Version)); err != nil {
		return fmt.Errorf("no binary to roll back to: %w", err)
	}
	st.Pending = &pending{Component: KubeAPI, Previous: a.Version}
	if err := a.saveState(st); err != nil {
		return err
	}
	if err := a.rollbackLater(ctx); err != nil {
		return err // the next pass finds the switch interrupted and starts again
	}
	if err := a.link(KubeAPI, to); err != nil {
		return err
	}
	if err := a.Systemd.RestartSoon(ctx, unit(KubeAPI)); err != nil {
		return err
	}
	a.restarting = true
	return nil
}

// rollbackLater has this binary call RollbackSelf, unless the timer is cancelled first.
func (a *Agent) rollbackLater(ctx context.Context) error {
	return a.Systemd.RunAfter(ctx, RollbackTimer, a.HealthTimeout, a.path(KubeAPI, a.Version), RollbackCommand, "-"+DirFlag, a.Dir)
}

// resume ends the switch an earlier process left pending. A kubelet's is undone, to be
// made again when the target is read; the agent's own is what started this process.
func (a *Agent) resume(ctx context.Context, st *state) error {
	p := st.Pending
	if p.ofFiles() {
		return a.resumeFiles(ctx, st)
	}
	if p.Component == Containerd {
		return a.resumeRuntime(ctx, st)
	}
	if p.Component != KubeAPI {
		if err := a.link(p.Component, p.Previous); err != nil {
			return err
		}
		if err := a.Systemd.Restart(ctx, unit(Kubelet)); err != nil {
			log.FromContext(ctx).Error(err, "restart after an interrupted switch", "component", p.Component)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		st.Pending = nil
		if err := a.saveState(st); err != nil {
			return err
		}
		if st.Failure != nil { // it was fail that was interrupted
			a.pruneFailed(ctx)
		}
		return nil
	}

	switch {
	case p.RolledBack != "" && a.Version != p.Previous: // the restart did not happen
		return a.rollbackSelf(ctx, st, p.RolledBack)
	case p.RolledBack != "":
		return a.fail(ctx, st, edgev1.ReasonRolledBack, p.RolledBack)
	case a.Version == p.Previous: // stopped before the restart: put the link back and start again
		if err := a.link(KubeAPI, p.Previous); err != nil {
			return err
		}
	default:
		// Less than the rollback timer, which started earlier and does not know the cause.
		if err := a.waitHealthy(ctx, KubeAPI, a.HealthTimeout*9/10); ctx.Err() != nil {
			return ctx.Err()
		} else if err != nil {
			return a.rollbackSelf(ctx, st, a.selfFailed(st, err.Error()))
		}
	}
	if err := a.Systemd.Cancel(ctx, RollbackTimer); err != nil {
		return err
	}
	unlock, err := a.lockState(ctx, st)
	if err != nil {
		return err
	}
	defer unlock()
	if st.Pending == nil || st.Pending.RolledBack != "" { // the timer was first
		return nil
	}
	st.Pending = nil
	if st.Attempt != nil && a.Version != p.Previous {
		st.Attempt.KubeAPI = p.Previous // for previousSelf
	}
	if err := a.saveState(st); err != nil {
		return err
	}
	if a.Version != p.Previous { // else the new binary is still to be used
		a.prune(ctx, KubeAPI, p.Previous)
	}
	return nil
}

// RollbackSelf restores the previous 2k8s-kube-api, or its files, unless the new ones were found healthy.
// The binary that ran before the change runs it from a timer; so does each one that is there, when
// systemd has given up on 2k8s-kube-api.
func (a *Agent) RollbackSelf(ctx context.Context) error {
	st := &state{}
	unlock, err := a.lockState(ctx, st)
	if err != nil {
		return err
	}
	defer unlock()
	switch p := st.Pending; {
	case p == nil:
	case p.ofFiles(): // also half way: without the units nobody else can go on
		return a.endFilesLocked(ctx, st, giveUp, "2k8s-kube-api: not healthy in time")
	case p.Component == KubeAPI && p.RolledBack == "":
		return a.rollbackSelf(ctx, st, a.selfFailed(st, fmt.Sprintf("not healthy within %s", a.HealthTimeout)))
	}
	return nil
}

func (a *Agent) selfFailed(st *state, cause string) string {
	return fmt.Sprintf("%s %s: %s; the previous %[1]s was restored", KubeAPI, st.Attempt.Target.KubeAPI, cause)
}

func (a *Agent) rollbackSelf(ctx context.Context, st *state, reason string) error {
	st.Pending.RolledBack = reason
	if err := a.link(KubeAPI, st.Pending.Previous); err != nil {
		return err
	}
	if err := a.saveState(st); err != nil {
		return err
	}
	if err := a.Systemd.RestartSoon(ctx, unit(KubeAPI)); err != nil {
		return err
	}
	a.restarting = true
	return nil
}

// fail gives up the attempt. The target is installed whole or not at all, so the kubelet
// that ran before it is restored, and containerd and runc.
func (a *Agent) fail(ctx context.Context, st *state, reason, msg string) error {
	now, err := a.linked(Kubelet)
	if err != nil {
		return err
	}
	before, runtime := st.Attempt.Kubelet, st.Attempt.Runtime
	st.Failure = &failure{Target: st.Attempt.Target, verdict: verdict{reason, msg}}
	st.Pending, st.Attempt = nil, nil
	if runtime != nil && runtime.runtimeVersions != a.installedRuntime() {
		st.Pending = &pending{Component: Containerd, Runtime: runtime}
		if now != before {
			st.Pending.Previous = before
		}
		st.Failure.Message = msg + "; the containerd of before is restored"
		if err := a.saveState(st); err != nil {
			return err
		}
		restored := a.restoreRuntime(ctx, st)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		st.Pending = nil
		st.Failure.Message = msg + "; " + restored
	} else if now != before {
		// Should the agent stop here, resume does the rest.
		st.Pending = &pending{Component: Kubelet, Previous: before}
		st.Failure.Message = msg + "; the previous kubelet is restored"
		if err := a.saveState(st); err != nil {
			return err
		}
		restored, err := a.restore(ctx, Kubelet, before)
		if err != nil {
			return err
		}
		st.Pending = nil
		st.Failure.Message = msg + "; " + restored
	}
	if err := a.saveState(st); err != nil {
		return err
	}
	a.pruneFailed(ctx)
	return nil
}

// pruneFailed removes the binaries of a target that was given up.
func (a *Agent) pruneFailed(ctx context.Context) {
	for _, c := range []Component{Kubelet, KubeAPI, Containerd, Runc} {
		a.prune(ctx, c, "")
	}
}

// waitHealthy waits until a component is healthy, its unit has failed, or time is up.
func (a *Agent) waitHealthy(ctx context.Context, c Component, timeout time.Duration) error {
	return a.waitFor(ctx, unit(c), timeout, a.HealthPoll, func() error { return a.Health.Healthy(ctx, c) })
}

// hopeless is an error that time does not cure.
type hopeless struct{ error }

// waitFor waits until a check passes, the unit has failed, or time is up. Its pauses grow up to longest.
func (a *Agent) waitFor(ctx context.Context, unit string, timeout, longest time.Duration, check func() error) error {
	start := a.Clock.Now()
	for pause := a.HealthPoll; ; pause = min(2*pause, max(longest, a.HealthPoll)) {
		err := check()
		if _, ok := errors.AsType[hopeless](err); ok || err == nil || ctx.Err() != nil {
			return err
		}
		if failed, ferr := a.Systemd.Failed(ctx, unit); ferr == nil && failed {
			return fmt.Errorf("the unit failed: %w", err)
		}
		if a.Clock.Since(start) >= timeout {
			return fmt.Errorf("not healthy within %s: %w", timeout, err)
		}
		a.Clock.Sleep(pause)
	}
}

// report writes the condition, the running versions, the digest of the settings in use, "" for others than
// the cluster's, and the failed target. The condition goes first: upgrade-node.sh reads its reason when it sees
// the failed target.
func (a *Agent) report(ctx context.Context, n *corev1.Node, st *state, settings string, problem *verdict) error {
	running, err := a.Running()
	switch {
	case st.Failure != nil:
		problem = &st.Failure.verdict
	case problem != nil:
	case st.FilesFailure != nil:
		problem = &st.FilesFailure.verdict
	case st.SettingsFailure != nil:
		problem = &st.SettingsFailure.verdict
	case err != nil:
		problem = &verdict{edgev1.ReasonInstallFailed, err.Error()}
	case st.ConfigFailure != nil:
		problem = &st.ConfigFailure.verdict
	}
	status := corev1.ConditionFalse
	if problem == nil {
		status = corev1.ConditionTrue
		problem = &verdict{edgev1.ReasonCurrent, fmt.Sprintf("%s%s", running, a.overridden())}
	}
	if serr := a.setCondition(ctx, n, status, problem.Reason, problem.Message); serr != nil || err != nil {
		return errors.Join(err, serr)
	}

	orig := n.DeepCopy()
	if st.Pending == nil { // else the linked kubelet may not be the one that runs
		nodes.SetAnnotation(n, edgev1.AnnotationVersion, nodes.Encode(running))
	}
	if settings != "" {
		nodes.SetAnnotation(n, edgev1.AnnotationSettings, settings[:16])
	}
	if st.Failure != nil {
		nodes.SetAnnotation(n, edgev1.AnnotationFailedTarget, nodes.Encode(st.Failure.Target))
	} else {
		delete(n.Annotations, edgev1.AnnotationFailedTarget)
	}
	if maps.Equal(n.Annotations, orig.Annotations) {
		return nil
	}
	return a.Client.Patch(ctx, n, client.MergeFrom(orig))
}

// setCondition writes EdgeSoftwareCurrent when it changes; the strategic patch leaves the
// kubelet's own conditions alone.
func (a *Agent) setCondition(ctx context.Context, n *corev1.Node, s corev1.ConditionStatus, reason, msg string) error {
	orig := n.DeepCopy()
	want := corev1.NodeCondition{Type: edgev1.ConditionEdgeSoftwareCurrent, Status: s, Reason: reason, Message: brief(msg, 4000)}
	if !nodes.SetCondition(n, want, metav1.NewTime(a.Clock.Now())) {
		return nil
	}
	return a.Client.Status().Patch(ctx, n, client.StrategicMergeFrom(orig))
}

// Running returns the installed versions, and the agent's own.
func (a *Agent) Running() (edgev1.Versions, error) {
	k, err := a.linked(Kubelet)
	v := edgev1.Versions{Kubelet: k, KubeAPI: a.Version}
	if a.Runtime != nil {
		r := a.installedRuntime()
		v.Containerd, v.Runc = cmp.Or(r.Containerd, edgev1.HostsOwn), cmp.Or(r.Runc, edgev1.HostsOwn)
	}
	return v, err
}

func parseTarget(s string) (edgev1.Target, error) {
	var t edgev1.Target
	if err := json.Unmarshal([]byte(s), &t); err != nil {
		return t, fmt.Errorf("target version %.200q: %w", s, err)
	}
	for _, v := range []string{t.Kubelet, t.KubeAPI} {
		if !versionRE.MatchString(v) {
			return t, fmt.Errorf("target version %.200q: %.200q is not a version", s, v)
		}
	}
	for _, v := range []string{t.Containerd, t.Runc} {
		if v != "" && v != edgev1.HostsOwn && !runtimeVersionRE.MatchString(v) {
			return t, fmt.Errorf("target version %.200q: %.200q is not a version", s, v)
		}
	}
	return t, nil
}

func unit(c Component) string { return string(c) + ".service" }
