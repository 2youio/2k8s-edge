package nodes

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

func node(labels, annotations map[string]string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Labels: labels, Annotations: annotations}}
}

func TestAutonomySeconds(t *testing.T) {
	const k = "edge.2you.io/autonomy-seconds"
	for _, tc := range []struct {
		name  string
		label string
		site  string
		want  int64 // -1 is no limit
	}{
		{"default", "", "", -1},
		{"bad label and no site", "1h", "", -1},
		{"site value", "", "172800", 172800},
		{"label overrides site", "3600", "172800", 3600},
		{"zero label", "0", "172800", 0},
		{"bad label falls back to site", "1h", "172800", 172800},
		{"more than a Duration holds", "9000000000000000000", "", 3153600000},
		{"negative label falls back to site", "-1", "172800", 172800},
	} {
		n := node(map[string]string{}, map[string]string{})
		if tc.label != "" {
			n.Labels[k] = tc.label
		}
		if tc.site != "" {
			n.Annotations[k] = tc.site
		}
		if got := ptr.Deref(AutonomySeconds(n), -1); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestSiteLocal(t *testing.T) {
	const k = "edge.2you.io/site-local"
	if _, ok := SiteLocal(node(nil, nil)); ok {
		t.Error("unset site-local reported as set")
	}
	if on, ok := SiteLocal(node(nil, map[string]string{k: "true"})); !on || !ok {
		t.Error("site value not read")
	}
	if on, ok := SiteLocal(node(map[string]string{k: "false"}, map[string]string{k: "true"})); on || !ok {
		t.Error("label does not override the site")
	}
}

func TestReported(t *testing.T) {
	if _, ok := Reported(node(nil, nil)); ok {
		t.Error("no annotation, but reported")
	}
	if _, ok := Reported(node(nil, map[string]string{edgev1.AnnotationVersion: "{"})); ok {
		t.Error("bad annotation reported")
	}
	want := edgev1.Versions{Kubelet: "v1", KubeAPI: "2"}
	if v, ok := Reported(node(nil, map[string]string{edgev1.AnnotationVersion: Encode(want)})); !ok || v != want {
		t.Errorf("got %v %v", v, ok)
	}
}

func TestSetAnnotation(t *testing.T) {
	n := node(nil, nil)
	SetAnnotation(n, "a", "")
	if n.Annotations != nil {
		t.Error("removing from nothing changed the object")
	}
	SetAnnotation(n, "a", "1")
	if n.Annotations["a"] != "1" {
		t.Error("not set")
	}
	SetAnnotation(n, "a", "")
	if _, ok := n.Annotations["a"]; ok {
		t.Error("not removed")
	}
}

func TestOlder(t *testing.T) {
	at := func(name string, sec int64) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.Unix(sec, 0)}}
	}
	if !Older(at("b", 1), at("a", 2)) || Older(at("a", 2), at("b", 1)) {
		t.Error("the creation time must decide")
	}
	if !Older(at("a", 1), at("b", 1)) || Older(at("b", 1), at("a", 1)) || Older(at("a", 1), at("a", 1)) {
		t.Error("the name must decide between equals")
	}
}
