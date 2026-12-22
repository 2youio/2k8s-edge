package upgrade

import (
	"cmp"
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodejob"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// needsStep reports whether a node has yet to get the upgrade's host step.
func (x *run) needsStep(n *corev1.Node) bool {
	s := x.u.Spec.HostStep
	return s != nil && n.Labels[edgev1.LabelHostStep] != s.Revision
}

// stepsUndrained reports whether a node gets the host step with its pods in place.
func (x *run) stepsUndrained(n *corev1.Node) bool {
	return x.needsStep(n) && x.u.Spec.HostStep.WithoutDrain && x.runsTarget(n)
}

// beginStep goes on to the host step on a node that was not Ready, and so has not been drained.
func (x *run) beginStep(n *corev1.Node, rec nodeRecord) {
	phase := phaseDraining
	if x.stepsUndrained(n) {
		phase = phaseStepping
	}
	x.setPhase(x.change(n), rec, phase)
}

// awaitStep makes the Job of the host step, and sets the target versions once it has succeeded, also
// on a node that has them: that the node is Ready is seen there.
func (x *run) awaitStep(ctx context.Context, n *corev1.Node, rec nodeRecord) (bool, string) {
	timeout := x.u.Spec.NodeTimeoutOrDefault()
	deadline := rec.Since.Add(timeout)
	// The pod is deleted at the deadline, and with it why it did not run: so one look before.
	late := x.now.Add(x.r.Poll).After(deadline)
	if !rec.Job && x.u.Spec.Stop {
		res, err := x.r.HostStep.Result(ctx, x.u, n) // a pass before may have made it, and could not note that
		switch {
		case err != nil:
			return x.tryAgain(n, fmt.Errorf("host step: %w", err))
		case !res.Found:
			return true, "not upgraded: the upgrade was stopped before the host step"
		}
		rec.Job = true
	}
	if !rec.Job && !late {
		if x.stepErr != nil {
			return false, "" // Complete says why
		}
		if err := x.r.HostStep.Start(ctx, x.step, x.u, n, x.now, deadline); err != nil {
			return x.tryAgain(n, fmt.Errorf("host step: %w", err))
		}
		rec.Job = true
		x.change(n).Annotations[edgev1.AnnotationUpgrade] = nodes.Encode(rec)
		return false, ""
	}
	res, err := x.r.HostStep.Result(ctx, x.u, n)
	if err != nil && !late {
		return x.tryAgain(n, fmt.Errorf("host step: %w", err))
	}
	switch {
	case err != nil:
		res.Detail = err.Error()
	case !res.Found && !rec.Job: // else a pass before made it, and could not note that
		reason := "host step: its Job could not be made within " + timeout.String()
		if x.stepErr != nil {
			return true, reason + ": " + x.stepErr.Error()
		}
		return true, reason + x.because(n)
	case !res.Found:
		res.Detail = "its Job is gone"
	case res.Active && !nodes.IsReady(n):
		res.Detail = cmp.Or(res.Detail, "its Job is at work") + "; the node is not Ready"
	}
	switch {
	case res.Succeeded:
		m := x.change(n)
		nodes.SetLabel(m, edgev1.LabelHostStep, x.u.Spec.HostStep.Revision)
		x.setTarget(m, rec)
		return false, ""
	case res.Found && !res.Active:
		return true, "host step: " + cmp.Or(nodejob.LastLines(res.Message), res.Detail, "its Job has failed")
	case late:
		reason := "host step: not done within " + timeout.String()
		if res.Detail != "" {
			reason += ": " + res.Detail
		}
		return true, reason
	}
	return false, "host step: " + cmp.Or(res.Detail, "its Job is at work")
}
