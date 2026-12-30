package calico

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/apitest"
	"github.com/2youio/2k8s-edge/internal/apitest/policy"
)

var pools = schema.GroupVersionResource{Group: "crd.projectcalico.org", Version: "v1", Resource: "ippools"}

// pool returns an IPPool with labels and annotations, each a name and a value in turn.
func pool(cidr string, labels, annotations []string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"cidr": cidr, "natOutgoing": true}}}
	u.SetGroupVersionKind(pools.GroupVersion().WithKind("IPPool"))
	u.SetName("a")
	pairs := func(list []string) map[string]string {
		if list == nil {
			return nil
		}
		m := map[string]string{}
		for i := 0; i < len(list); i += 2 {
			m[list[i]] = list[i+1]
		}
		return m
	}
	u.SetLabels(pairs(labels))
	u.SetAnnotations(pairs(annotations))
	return u
}

func TestPoolPolicy(t *testing.T) {
	admit := policy.All(t, "..")
	const cidr, other = "10.65.0.0/20", "10.66.0.0/20"
	site := []string{edgev1.LabelPoolSite, "a"}
	both := []string{"team", "x", edgev1.LabelPoolSite, "a"}
	bare, own := pool(cidr, nil, nil), pool(cidr, site, nil)
	for _, tc := range []struct {
		name     string
		old, new *unstructured.Unstructured
		allowed  bool
	}{
		{"make one of a Site", nil, own, true},
		{"make another", nil, bare, false},
		{"make another with labels", nil, pool(cidr, []string{"team", "x"}, nil), false},
		{"delete one of a Site", own, nil, true},
		{"delete another", bare, nil, false},
		{"change one of a Site", own, pool(other, site, []string{edgev1.AnnotationPoolDisabled, "now"}), true},
		{"change another", bare, pool(other, nil, nil), false},
		{"take one over", bare, own, true},
		{"take over one with labels", pool(cidr, []string{"team", "x"}, []string{"b", "c"}), pool(cidr, both, []string{"b", "c"}), true},
		{"take one over and change it", bare, pool(other, site, nil), false},
		{"take one over and annotate it", bare, pool(cidr, site, []string{"b", "c"}), false},
		{"take one over and drop a label", pool(cidr, []string{"team", "x"}, nil), own, false},
		{"take one over and change a label", pool(cidr, []string{"team", "y"}, nil), pool(cidr, both, nil), false},
		{"give one back", own, bare, false},
		{"give one to another Site", own, pool(cidr, []string{edgev1.LabelPoolSite, "b"}, nil), false},
	} {
		w := apitest.Write{Request: apitest.Request{User: policy.HubUser}, Resource: pools, Object: tc.new, Old: tc.old}
		if err := admit(w); (err == nil) != tc.allowed {
			t.Errorf("%s: %v", tc.name, err)
		}
		w.User = "admin"
		if err := admit(w); err != nil {
			t.Errorf("%s: another user is refused: %v", tc.name, err)
		}
	}
}
