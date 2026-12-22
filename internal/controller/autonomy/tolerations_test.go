package autonomy

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

const day = 86400

// tol is a NoExecute toleration of a taint, or of all without a key; forever if seconds is negative.
func tol(key string, seconds int64) corev1.Toleration {
	t := corev1.Toleration{Key: key, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute}
	if seconds >= 0 {
		t.TolerationSeconds = ptr.To(seconds)
	}
	return t
}

func TestLengthen(t *testing.T) {
	const unreachable, notReady = corev1.TaintNodeUnreachable, corev1.TaintNodeNotReady
	other := corev1.Toleration{Key: "gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}
	noSchedule := corev1.Toleration{Key: unreachable, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}
	equal := corev1.Toleration{Key: unreachable, Operator: corev1.TolerationOpEqual, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: ptr.To[int64](300)}
	equalLong := *equal.DeepCopy()
	equalLong.TolerationSeconds = ptr.To[int64](day)
	numeric := corev1.Toleration{Key: unreachable, Operator: corev1.TolerationOpGt, Value: "5", Effect: corev1.TaintEffectNoExecute}
	type tols = []corev1.Toleration
	for _, tc := range []struct {
		name     string
		in, want tols  // want is nil for no change
		seconds  int64 // negative is for ever
	}{
		{"the apiserver's defaults", tols{other, tol(notReady, 300), tol(unreachable, 300)}, tols{other, tol(notReady, day), tol(unreachable, day)}, day},
		{"none", nil, tols{tol(notReady, day), tol(unreachable, day)}, day},
		{"none, and no autonomy", nil, nil, 0},
		{"one of two", tols{tol(unreachable, 300), tol(notReady, -1)}, tols{tol(unreachable, day), tol(notReady, -1)}, day},
		{"as long", tols{tol(unreachable, day), tol(notReady, day)}, nil, day},
		{"longer", tols{tol(unreachable, 2*day), tol(notReady, 2*day)}, nil, day},
		{"forever", tols{tol(unreachable, -1), tol(notReady, -1)}, nil, day},
		{"everything forever", tols{{Operator: corev1.TolerationOpExists}}, nil, day},
		{"everything for a while", tols{tol("", 600)}, tols{tol(unreachable, day), tol(notReady, day), tol("", 600)}, day},
		{"the first that matches counts", tols{tol("", 60), tol(unreachable, -1), tol(notReady, -1)},
			tols{tol(unreachable, day), tol(notReady, day), tol("", 60), tol(unreachable, -1), tol(notReady, -1)}, day},
		{"the defaults for ever", tols{other, tol(notReady, 300), tol(unreachable, 300)}, tols{other, tol(notReady, -1), tol(unreachable, -1)}, -1},
		{"longer is not for ever", tols{tol(unreachable, 2*day), tol(notReady, -1)}, tols{tol(unreachable, -1), tol(notReady, -1)}, -1},
		{"everything for ever twice", tols{{Operator: corev1.TolerationOpExists}}, nil, -1},
		{"with a value", tols{equal, tol(notReady, -1)}, tols{equalLong, tol(notReady, -1)}, day},
		{"another effect or a number", tols{noSchedule, numeric, tol(notReady, -1)}, tols{tol(unreachable, day), noSchedule, numeric, tol(notReady, -1)}, day},
	} {
		before := (&corev1.PodSpec{Tolerations: tc.in}).DeepCopy().Tolerations
		seconds := tol("", tc.seconds).TolerationSeconds
		got := lengthen(tc.in, seconds)
		if (got == nil) != (tc.want == nil) || !equality.Semantic.DeepEqual(got, tc.want) {
			t.Errorf("%s:\n%+v, want\n%+v", tc.name, got, tc.want)
		}
		if !equality.Semantic.DeepEqual(before, tc.in) {
			t.Errorf("%s: the pod's own list changed", tc.name)
		}
		if got != nil && lengthen(got, seconds) != nil {
			t.Errorf("%s: not enough the first time", tc.name)
		}
	}
}

func TestExempt(t *testing.T) {
	for name, p := range map[string]corev1.Pod{
		"label":       {ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"edge.2you.io/autonomy": "false"}}},
		"annotation":  {ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"edge.2you.io/autonomy": "false"}}},
		"static":      {ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{corev1.MirrorPodAnnotationKey: "x"}}},
		"terminating": {ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: ptr.To(metav1.Now())}},
		"succeeded":   {Status: corev1.PodStatus{Phase: corev1.PodSucceeded}},
		"failed":      {Status: corev1.PodStatus{Phase: corev1.PodFailed}},
	} {
		if !exempt(&p) {
			t.Errorf("%s: not left alone", name)
		}
	}
	if exempt(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"edge.2you.io/autonomy": "true"}}}) {
		t.Error("autonomy: true is left alone")
	}
}
