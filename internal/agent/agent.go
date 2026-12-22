// Package agent is the node agent of 2k8s-kube-api: it installs the kubelet and
// 2k8s-kube-api versions its Node names, applies the cluster's kubelet config, rolls back
// what does not become healthy, and reports on the Node.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// Component is a piece of edge software; it is also the name of its binary and unit.
type Component string

// The components the agent installs.
const (
	Kubelet Component = "kubelet"
	KubeAPI Component = "2k8s-kube-api"
)

// RollbackCommand is the 2k8s-kube-api subcommand that must call Agent.RollbackSelf.
const RollbackCommand = "rollback"

const rollbackTimer = "2k8s-kube-api-rollback"

// Artifact is a binary of a build.
type Artifact struct {
	Component Component
	Version   string
}

// Fetcher reads the build's artefacts through the tunnel.
type Fetcher interface {
	// Digest returns the SHA-256 the build gives for the artifact, in hex.
	Digest(ctx context.Context, build string, a Artifact) (string, error)
	Fetch(ctx context.Context, build string, a Artifact) (io.ReadCloser, error)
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
	// Dir holds bin/, the kubelet's config and the agent's state.
	Dir     string
	Fetcher Fetcher
	Systemd Systemd
	Health  Health
	Clock   clock.Clock
	// HealthTimeout is how long a new binary or config may take to be healthy.
	HealthTimeout, HealthPoll time.Duration
	// Interval is how often Run looks again without a wake-up.
	Interval time.Duration

	// restarting is set once the agent has asked systemd to restart it.
	restarting bool
}

// Defaults of the Agent's times. Interval plus a restart stays within 5 minutes.
const (
	DefaultHealthTimeout = 5 * time.Minute
	DefaultHealthPoll    = 2 * time.Second
	DefaultInterval      = 2 * time.Minute
)

// Run reconciles at the start, on each wake-up and every Interval, until ctx ends.
func (a *Agent) Run(ctx context.Context, wake <-chan struct{}) error {
	for {
		if err := a.Reconcile(ctx); err != nil && ctx.Err() == nil {
			log.FromContext(ctx).Error(err, "node agent")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		case <-a.Clock.After(a.Interval):
		}
	}
}

// verdict is what the EdgeSoftwareCurrent condition should say when it is not Current.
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
	if err != nil {
		return err
	}
	if st.Pending != nil { // also without the tunnel: a rollback needs no API
		if err := a.resume(ctx, st); err != nil || a.restarting {
			return err
		}
	}
	var n corev1.Node
	if err := a.Client.Get(ctx, client.ObjectKey{Name: a.NodeName}, &n); err != nil {
		return err
	}
	if err := a.reportFailure(ctx, &n, st); err != nil {
		return err
	}
	problem, err := a.applyVersions(ctx, &n, st)
	if err != nil || a.restarting {
		return err
	}
	if err := a.reportFailure(ctx, &n, st); err != nil {
		return err
	}
	cfgErr := a.applyConfig(ctx, &n, st)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if problem == nil {
		problem = st.ConfigFailure.asVerdict()
	}
	return errors.Join(cfgErr, a.report(ctx, &n, problem))
}

var versionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)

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
	if failed, err := parseTarget(n.Annotations[edgev1.AnnotationFailedTarget]); err == nil && failed == target {
		return nil, nil
	}
	running, err := a.running()
	if err != nil {
		return &verdict{edgev1.ReasonInstallFailed, err.Error()}, nil
	}
	if running == target.Versions {
		if st.Attempt != nil {
			st.Attempt = nil
			return nil, a.saveState(st)
		}
		return nil, nil
	}

	if err := a.setCondition(ctx, n, corev1.ConditionFalse, edgev1.ReasonInstalling,
		fmt.Sprintf("installing kubelet %s and 2k8s-kube-api %s", target.Kubelet, target.KubeAPI)); err != nil {
		return nil, err
	}
	if st.Attempt == nil || st.Attempt.Target != target {
		st.Attempt = &attempt{Target: target, Before: running}
	}
	// Every binary is fetched and checked before any is installed.
	for _, art := range []Artifact{{Kubelet, target.Kubelet}, {KubeAPI, target.KubeAPI}} {
		if art.Version == versionOf(running, art.Component) {
			continue
		}
		var bad digestError
		switch err := a.fetch(ctx, target.Build, art); {
		case errors.As(err, &bad):
			return nil, a.fail(ctx, st, edgev1.ReasonDigestMismatch, bad.Error())
		case err != nil:
			return &verdict{edgev1.ReasonFetchFailed, fmt.Sprintf("%s %s: %v", art.Component, art.Version, err)}, ctx.Err()
		}
	}
	if target.Kubelet != running.Kubelet {
		if err := a.switchKubelet(ctx, st, running.Kubelet, target.Kubelet); err != nil || st.Failure != nil {
			return nil, err
		}
	}
	if target.KubeAPI != running.KubeAPI {
		if err := a.switchSelf(ctx, st, target.KubeAPI); err != nil {
			return &verdict{edgev1.ReasonInstallFailed, err.Error()}, ctx.Err()
		}
	}
	return nil, nil
}

func (a *Agent) switchKubelet(ctx context.Context, st *state, from, to string) error {
	st.Pending = &pending{Component: Kubelet, Previous: from}
	if err := a.saveState(st); err != nil {
		return err
	}
	if err := a.link(Kubelet, to); err != nil {
		return err
	}
	if err := a.Systemd.Restart(ctx, unit(Kubelet)); err != nil {
		return a.rollbackKubelet(ctx, st, err)
	}
	return a.settleKubelet(ctx, st)
}

// switchSelf restarts into another 2k8s-kube-api. The previous binary is set to roll it
// back from a timer, as a new one that cannot start cannot do it.
func (a *Agent) switchSelf(ctx context.Context, st *state, to string) error {
	if _, err := os.Stat(a.binary(KubeAPI, a.Version)); err != nil {
		return fmt.Errorf("no binary to roll back to: %w", err)
	}
	st.Pending = &pending{Component: KubeAPI, Previous: a.Version}
	if err := a.saveState(st); err != nil {
		return err
	}
	if err := a.Systemd.RunAfter(ctx, rollbackTimer, a.HealthTimeout, a.binary(KubeAPI, a.Version), RollbackCommand); err != nil {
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

// settleKubelet keeps a switched kubelet that becomes healthy and rolls back one that does not.
func (a *Agent) settleKubelet(ctx context.Context, st *state) error {
	if err := a.waitHealthy(ctx, Kubelet); ctx.Err() != nil {
		return ctx.Err()
	} else if err != nil {
		return a.rollbackKubelet(ctx, st, err)
	}
	previous := st.Pending.Previous
	st.Pending = nil
	if err := a.saveState(st); err != nil {
		return err
	}
	a.prune(ctx, Kubelet, previous, st.Attempt.Before.Kubelet)
	return nil
}

// resume ends the switch an earlier process left pending. That process may have stopped
// before the restart, so the kubelet is restarted again.
func (a *Agent) resume(ctx context.Context, st *state) error {
	p := st.Pending
	switch p.Component {
	case configPending:
		return a.undoConfig(ctx, st)
	case Kubelet:
		if err := a.Systemd.Restart(ctx, unit(Kubelet)); err != nil {
			return a.rollbackKubelet(ctx, st, err)
		}
		return a.settleKubelet(ctx, st)
	}

	switch {
	case p.RolledBack:
		return a.fail(ctx, st, edgev1.ReasonRolledBack, p.Message)
	case a.Version == p.Previous: // stopped before the restart: put the link back and start again
		if err := a.link(KubeAPI, p.Previous); err != nil {
			return err
		}
	default:
		if err := a.waitHealthy(ctx, KubeAPI); ctx.Err() != nil {
			return ctx.Err()
		} else if err != nil {
			if err := a.rollbackSelf(ctx, st, err.Error()); err != nil {
				return err
			}
			a.restarting = true
			return nil
		}
	}
	if err := a.Systemd.Cancel(ctx, rollbackTimer); err != nil {
		return err
	}
	st.Pending = nil
	if err := a.saveState(st); err != nil {
		return err
	}
	a.prune(ctx, KubeAPI, p.Previous)
	return nil
}

func (a *Agent) rollbackKubelet(ctx context.Context, st *state, cause error) error {
	msg := fmt.Sprintf("kubelet %s: %v; %s was restored", st.Attempt.Target.Kubelet, cause, st.Pending.Previous)
	return a.fail(ctx, st, edgev1.ReasonRolledBack, msg)
}

// RollbackSelf restores the previous 2k8s-kube-api unless the new one was found healthy.
// The previous binary runs it from the timer that switchSelf set.
func (a *Agent) RollbackSelf(ctx context.Context) error {
	st, err := a.loadState()
	if err != nil || st.Pending == nil || st.Pending.Component != KubeAPI || st.Pending.RolledBack {
		return err
	}
	return a.rollbackSelf(ctx, st, fmt.Sprintf("not healthy within %s", a.HealthTimeout))
}

func (a *Agent) rollbackSelf(ctx context.Context, st *state, cause string) error {
	p := st.Pending
	p.RolledBack = true
	p.Message = fmt.Sprintf("2k8s-kube-api %s: %s; %s was restored", st.Attempt.Target.KubeAPI, cause, p.Previous)
	if err := a.link(KubeAPI, p.Previous); err != nil {
		return err
	}
	if err := a.saveState(st); err != nil {
		return err
	}
	return a.Systemd.RestartSoon(ctx, unit(KubeAPI))
}

// fail gives up the attempt: it restores the kubelet that ran before it, as the target
// is installed whole or not at all, and keeps the failure until it is reported.
func (a *Agent) fail(ctx context.Context, st *state, reason, msg string) error {
	before := st.Attempt.Before.Kubelet
	now, err := a.linked(Kubelet)
	if err != nil {
		return err
	}
	if now != before {
		if err := a.link(Kubelet, before); err != nil {
			return err
		}
		err := a.Systemd.Restart(ctx, unit(Kubelet))
		if err == nil {
			err = a.waitHealthy(ctx, Kubelet)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			msg += fmt.Sprintf("; kubelet %s is not healthy either: %v", before, err)
		}
	}
	st.Failure = &failure{Target: st.Attempt.Target, verdict: verdict{reason, msg}}
	st.Pending, st.Attempt = nil, nil
	return a.saveState(st)
}

// waitHealthy waits until a component is healthy, its unit has failed, or time is up.
func (a *Agent) waitHealthy(ctx context.Context, c Component) error {
	start := a.Clock.Now()
	for {
		err := a.Health.Healthy(ctx, c)
		if err == nil || ctx.Err() != nil {
			return err
		}
		if failed, ferr := a.Systemd.Failed(ctx, unit(c)); ferr == nil && failed {
			return fmt.Errorf("the unit failed: %w", err)
		}
		if a.Clock.Since(start) >= a.HealthTimeout {
			return fmt.Errorf("not healthy within %s: %w", a.HealthTimeout, err)
		}
		a.Clock.Sleep(a.HealthPoll)
	}
}

// reportFailure tells the hub that the target failed: the condition first, as the hub
// reads its reason when it sees the annotation.
func (a *Agent) reportFailure(ctx context.Context, n *corev1.Node, st *state) error {
	f := st.Failure
	if f == nil {
		return nil
	}
	if t, err := parseTarget(n.Annotations[edgev1.AnnotationTargetVersion]); err == nil && t == f.Target {
		if err := a.setCondition(ctx, n, corev1.ConditionFalse, f.Reason, f.Message); err != nil {
			return err
		}
		if err := a.annotate(ctx, n, edgev1.AnnotationFailedTarget, nodes.Encode(f.Target)); err != nil {
			return err
		}
	}
	st.Failure = nil
	return a.saveState(st)
}

// report writes the running versions and, unless a failed target still explains it, the
// condition.
func (a *Agent) report(ctx context.Context, n *corev1.Node, problem *verdict) error {
	running, err := a.running()
	if err != nil {
		return errors.Join(err, a.setCondition(ctx, n, corev1.ConditionFalse, edgev1.ReasonInstallFailed, err.Error()))
	}
	if err := a.annotate(ctx, n, edgev1.AnnotationVersion, nodes.Encode(running)); err != nil {
		return err
	}
	failed := n.Annotations[edgev1.AnnotationFailedTarget]
	switch {
	case failed != "" && failed == n.Annotations[edgev1.AnnotationTargetVersion]:
		return nil // the hub has yet to read the reason
	case problem != nil:
		return a.setCondition(ctx, n, corev1.ConditionFalse, problem.Reason, problem.Message)
	case failed != "" && targetFailed(nodes.Condition(n, edgev1.ConditionEdgeSoftwareCurrent)):
		return nil // the reason stays until the hub sets a new target
	}
	return a.setCondition(ctx, n, corev1.ConditionTrue, edgev1.ReasonCurrent,
		fmt.Sprintf("kubelet %s and 2k8s-kube-api %s", running.Kubelet, running.KubeAPI))
}

// targetFailed reports whether the condition explains a failed target.
func targetFailed(c *corev1.NodeCondition) bool {
	return c != nil && (c.Reason == edgev1.ReasonRolledBack || c.Reason == edgev1.ReasonDigestMismatch)
}

func (a *Agent) annotate(ctx context.Context, n *corev1.Node, key, value string) error {
	if n.Annotations[key] == value {
		return nil
	}
	orig := n.DeepCopy()
	nodes.SetAnnotation(n, key, value)
	return a.Client.Patch(ctx, n, client.MergeFrom(orig))
}

// setCondition writes EdgeSoftwareCurrent when it changes; the strategic patch leaves the
// kubelet's own conditions alone.
func (a *Agent) setCondition(ctx context.Context, n *corev1.Node, s corev1.ConditionStatus, reason, msg string) error {
	now := metav1.NewTime(a.Clock.Now())
	want := corev1.NodeCondition{Type: edgev1.ConditionEdgeSoftwareCurrent, Status: s, Reason: reason, Message: msg,
		LastHeartbeatTime: now, LastTransitionTime: now}
	orig := n.DeepCopy()
	if c := nodes.Condition(n, want.Type); c == nil {
		n.Status.Conditions = append(n.Status.Conditions, want)
	} else {
		if c.Status == s && c.Reason == reason && c.Message == msg {
			return nil
		}
		if c.Status == s {
			want.LastTransitionTime = c.LastTransitionTime
		}
		*c = want
	}
	return a.Client.Status().Patch(ctx, n, client.StrategicMergeFrom(orig))
}

// running returns the installed kubelet's version and the agent's own.
func (a *Agent) running() (edgev1.Versions, error) {
	k, err := a.linked(Kubelet)
	return edgev1.Versions{Kubelet: k, KubeAPI: a.Version}, err
}

func parseTarget(s string) (edgev1.Target, error) {
	var t edgev1.Target
	if err := json.Unmarshal([]byte(s), &t); err != nil {
		return t, fmt.Errorf("target version %q: %w", s, err)
	}
	for _, v := range []string{t.Kubelet, t.KubeAPI} {
		if !versionRE.MatchString(v) {
			return t, fmt.Errorf("target version %q: %q is not a version", s, v)
		}
	}
	return t, nil
}

func versionOf(v edgev1.Versions, c Component) string {
	if c == Kubelet {
		return v.Kubelet
	}
	return v.KubeAPI
}

func unit(c Component) string { return string(c) + ".service" }

func (a *Agent) binary(c Component, version string) string {
	return filepath.Join(a.Dir, "bin", string(c)+"-"+version)
}
