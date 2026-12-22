package hub

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/2youio/2k8s-edge/internal/apitest/policy"
)

func TestPodPolicy(t *testing.T) {
	refusal := policy.Load(t, "2k8s-hub-pod-images")
	old := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Image: "a"}}}}
	tolerant, other, init := old.DeepCopy(), old.DeepCopy(), old.DeepCopy()
	tolerant.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
	other.Spec.Containers[0].Image = "b"
	init.Spec.InitContainers = other.Spec.Containers
	if got := refusal(policy.HubUser, tolerant, nil, old); got != "" {
		t.Error(got)
	}
	for _, p := range []*corev1.Pod{other, init} {
		if refusal(policy.HubUser, p, nil, old) == "" {
			t.Errorf("%+v is allowed", p.Spec)
		}
		if got := refusal("admin", p, nil, old); got != "" {
			t.Errorf("another user is refused: %s", got)
		}
	}
}
