package target

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

func TestLongestAutonomy(t *testing.T) {
	node := func(seconds string) corev1.Node {
		n := corev1.Node{}
		if seconds != "" {
			n.Annotations = map[string]string{edgev1.AnnotationAutonomySeconds: seconds}
		}
		return n
	}
	for _, c := range []struct {
		nodes []corev1.Node
		want  *int64
	}{
		{[]corev1.Node{node("300"), node("60")}, ptr.To[int64](300)},
		{[]corev1.Node{node("60"), node("300")}, ptr.To[int64](300)},
		{[]corev1.Node{node("300"), node("")}, nil},
	} {
		if got := longestAutonomy(c.nodes); !ptr.Equal(got, c.want) {
			t.Errorf("%v: %v", c.nodes, got)
		}
	}
}
