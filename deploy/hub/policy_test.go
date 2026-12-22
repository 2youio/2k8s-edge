package hub

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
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

func TestNodeInputPolicy(t *testing.T) {
	refusal := policy.Load(t, "2k8s-hub-node-inputs")
	for name, refused := range map[string]bool{edgev1.NodeSettingsName: true, edgev1.ArtifactsName: true, edgev1.KubeletConfigName: true, "kube-root-ca.crt": true,
		"2k8s-hub-ca": false, "2k8s-kube-api-ca": false} {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: edgev1.Namespace, Name: name}}
		if got := refusal(policy.HubUser, cm, nil); (got != "") != refused {
			t.Errorf("%s: %q", name, got)
		}
		if got := refusal("admin", cm, nil); got != "" {
			t.Errorf("%s: another user is refused: %s", name, got)
		}
	}
	clients := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceSystem, Name: "extension-apiserver-authentication"}}
	if refusal(policy.HubUser, clients, nil) == "" || refusal("system:apiserver", clients, nil) != "" {
		t.Error("the CA of clients is not only the apiserver's to make")
	}
	if clients.Name = "2k8s-kube-api-ca"; refusal(policy.HubUser, clients, nil) != "" {
		t.Error("the hub's own CA is refused")
	}
}
