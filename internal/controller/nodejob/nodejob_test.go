package nodejob

import (
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestRead has what convert's TestResult does not: init containers, several containers, success.
func TestRead(t *testing.T) {
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "x", UID: "j1"}}
	waiting := func(reason string) corev1.ContainerStatus {
		return corev1.ContainerStatus{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}}
	}
	ended := func(code int32, msg string) corev1.ContainerStatus {
		return corev1.ContainerStatus{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: msg}}}
	}
	running := corev1.ContainerStatus{State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}
	type all = []corev1.ContainerStatus
	refused := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "x", Labels: map[string]string{"a": "b"},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "NodeAffinity", Message: "no such label"}}
	failed := job.DeepCopy()
	failed.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Message: "why"}}
	cl := fake.NewClientBuilder().WithObjects(failed, refused).Build()
	if got, err := Read(t.Context(), cl, client.ObjectKeyFromObject(job), client.MatchingLabels{"a": "b"}); err != nil || got.Detail != "NodeAffinity: no such label" {
		t.Errorf("a pod that the kubelet refuses: %+v, %v", got, err)
	}
	for name, c := range map[string]struct {
		init, main all
		end        batchv1.JobConditionType
		want       Result
	}{
		"init runs":         {all{running}, all{waiting("PodInitializing")}, "", Result{Found: true, Active: true}},
		"init has no image": {all{waiting("ErrImagePull")}, all{waiting("PodInitializing")}, "", Result{Found: true, Active: true, Detail: "ErrImagePull"}},
		"init failed":       {all{ended(1, "no disk")}, all{waiting("PodInitializing")}, batchv1.JobFailed, Result{Found: true, Message: "no disk", Detail: "why"}},
		"main failed":       {all{ended(0, "copied")}, all{ended(2, "no table"), ended(0, "bye")}, batchv1.JobFailed, Result{Found: true, Message: "no table", Detail: "why"}},
		"succeeded":         {nil, all{ended(0, "bye")}, batchv1.JobComplete, Result{Found: true, Succeeded: true, Detail: "why"}},
	} {
		j := job.DeepCopy()
		if c.end != "" {
			j.Status.Conditions = []batchv1.JobCondition{{Type: c.end, Status: corev1.ConditionTrue, Message: "why"}}
		}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "x", Labels: map[string]string{"a": "b"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}},
			Status: corev1.PodStatus{InitContainerStatuses: c.init, ContainerStatuses: c.main}}
		cl := fake.NewClientBuilder().WithObjects(j, pod).Build()
		if got, err := Read(t.Context(), cl, client.ObjectKeyFromObject(job), client.MatchingLabels{"a": "b"}); err != nil || got != c.want {
			t.Errorf("%s: %+v, %v, want %+v", name, got, err, c.want)
		}
	}
}
