package autonomy

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

// taints are those of a node that kube-controller-manager does not hear from.
var taints = []string{corev1.TaintNodeUnreachable, corev1.TaintNodeNotReady}

// exempt reports whether the pod is to be left alone.
func exempt(p *corev1.Pod) bool {
	_, mirror := p.Annotations[corev1.MirrorPodAnnotationKey]
	return mirror || p.DeletionTimestamp != nil || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed ||
		p.Labels[edgev1.KeyAutonomy] == "false" || p.Annotations[edgev1.KeyAutonomy] == "false"
}

// lengthen returns ts with each of the taints tolerated for at least the given seconds, nil for
// ever, or nil if they are already. It adds and lengthens only: a bound pod loses none.
func lengthen(ts []corev1.Toleration, seconds *int64) []corev1.Toleration {
	changed := false
	for _, key := range taints {
		taint := corev1.Taint{Key: key, Effect: corev1.TaintEffectNoExecute}
		// The first that matches is the one the taint manager goes by.
		i := slices.IndexFunc(ts, func(t corev1.Toleration) bool { return t.ToleratesTaint(klog.Background(), &taint, false) })
		now := new(int64(0))
		if i >= 0 {
			now = ts[i].TolerationSeconds
		}
		if now == nil || seconds != nil && *now >= *seconds {
			continue
		}
		if !changed {
			ts, changed = slices.Clone(ts), true
		}
		if i >= 0 && ts[i].Key == key {
			ts[i].TolerationSeconds = seconds
			continue
		}
		// One of all taints stays as it is, behind ours.
		ts = slices.Insert(ts, max(i, 0), corev1.Toleration{Key: key, Operator: corev1.TolerationOpExists,
			Effect: corev1.TaintEffectNoExecute, TolerationSeconds: seconds})
	}
	if !changed {
		return nil
	}
	return ts
}
