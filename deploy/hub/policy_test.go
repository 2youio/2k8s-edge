package hub

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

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
	if got := refusal(policy.HubUser, tolerant, old); got != "" {
		t.Error(got)
	}
	for _, p := range []*corev1.Pod{other, init} {
		if refusal(policy.HubUser, p, old) == "" {
			t.Errorf("%+v is allowed", p.Spec)
		}
		if got := refusal("admin", p, old); got != "" {
			t.Errorf("another user is refused: %s", got)
		}
	}
}

func TestNodeInputPolicy(t *testing.T) {
	refusal := policy.Load(t, "2k8s-hub-node-inputs")
	for name, refused := range map[string]bool{edgev1.NodeSettingsName: true, edgev1.ArtifactsName: true, edgev1.KubeletConfigName: true, edgev1.SiteSettingsName: true, "kube-root-ca.crt": true,
		"2k8s-hub-ca": false, "2k8s-kube-api-ca": false} {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: edgev1.Namespace, Name: name}}
		if got := refusal(policy.HubUser, cm); (got != "") != refused {
			t.Errorf("%s: %q", name, got)
		}
		if got := refusal("admin", cm); got != "" {
			t.Errorf("%s: another user is refused: %s", name, got)
		}
	}
	clients := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceSystem, Name: "extension-apiserver-authentication"}}
	if refusal(policy.HubUser, clients) == "" || refusal("system:apiserver", clients) != "" {
		t.Error("the CA of clients is not only the apiserver's to make")
	}
	if clients.Name = "2k8s-kube-api-ca"; refusal(policy.HubUser, clients) != "" {
		t.Error("the hub's own CA is refused")
	}
}

func TestServicePolicy(t *testing.T) {
	refusal := policy.Load(t, "2k8s-hub-services")
	old := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web", Labels: map[string]string{"a": "b"}, Annotations: map[string]string{"a": "b"}},
		Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "web"}, Ports: []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromString("http")}}}}
	plain := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web"}}
	for _, before := range []*corev1.Service{old, plain} {
		first := before.DeepCopy()
		metav1.SetMetaDataAnnotation(&first.ObjectMeta, edgev1.AnnotationZonesRefreshed, "1")
		again := first.DeepCopy()
		again.Annotations[edgev1.AnnotationZonesRefreshed] = "2"
		if got := refusal(policy.HubUser, first, before) + refusal(policy.HubUser, again, first); got != "" {
			t.Error(got)
		}
	}
	for name, change := range map[string]func(*corev1.Service){
		"selector":           func(s *corev1.Service) { s.Spec.Selector["app"] = "other" },
		"port":               func(s *corev1.Service) { s.Spec.Ports[0].TargetPort = intstr.FromInt32(81) },
		"external address":   func(s *corev1.Service) { s.Spec.ExternalIPs = []string{"192.0.2.1"} },
		"label":              func(s *corev1.Service) { s.Labels["c"] = "d" },
		"no labels":          func(s *corev1.Service) { s.Labels = nil },
		"finalizer":          func(s *corev1.Service) { s.Finalizers = []string{"a/b"} },
		"generated name":     func(s *corev1.Service) { s.GenerateName = "a" },
		"owner":              func(s *corev1.Service) { s.OwnerReferences = []metav1.OwnerReference{{Name: "a"}} },
		"another annotation": func(s *corev1.Service) { s.Annotations["c"] = "d" },
		"changed annotation": func(s *corev1.Service) { s.Annotations["a"] = "c" },
		"no annotations":     func(s *corev1.Service) { s.Annotations = nil },
	} {
		s := old.DeepCopy()
		change(s)
		if refusal(policy.HubUser, s, old) == "" {
			t.Errorf("%s: allowed", name)
		}
		if got := refusal("admin", s, old); got != "" {
			t.Errorf("%s: another user is refused: %s", name, got)
		}
	}
}
