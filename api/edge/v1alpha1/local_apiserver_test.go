package v1alpha1_test

import (
	"os"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// localAPIServer runs a kube-apiserver with the CRD of Sites.
func localAPIServer(t *testing.T) client.Client {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS names no directory with etcd and kube-apiserver")
	}
	te := &envtest.Environment{CRDDirectoryPaths: []string{crdDir + "/edge.2you.io_sites.yaml"}, ErrorIfCRDPathMissing: true}
	cfg, err := te.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = te.Stop() })
	c, err := client.New(cfg, client.Options{Scheme: nodes.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestRangeStays: a kube-apiserver compares a new spec with the status that is there, also when the
// request has no status, or another one.
func TestRangeStays(t *testing.T) {
	c := localAPIServer(t)
	s := &edgev1.Site{ObjectMeta: metav1.ObjectMeta{Name: "berlin"}}
	if err := c.Create(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	s.Status = edgev1.SiteStatus{PodCIDR: "10.64.32.0/20", NodeCIDRMaskSize: ptr.To[int32](26)}
	if err := c.Status().Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ patch, want string }{
		{`{"spec":{"podCIDR":"10.70.0.0/20"}}`, "has the range 10.64.32.0/20"},
		{`{"spec":{"podCIDR":"10.70.0.0/20"},"status":null}`, "has the range 10.64.32.0/20"},
		{`{"spec":{"podCIDR":"10.70.0.0/20"},"status":{"podCIDR":"10.70.0.0/20"}}`, "has the range 10.64.32.0/20"},
		{`{"spec":{"nodeCIDRMaskSize":25}}`, "has blocks of status.nodeCIDRMaskSize"},
		{`{"spec":{"autonomySeconds":5}}`, ""},
		{`{"spec":{"podCIDR":"10.64.32.0/20","nodeCIDRMaskSize":26}}`, ""},
	} {
		err := c.Patch(t.Context(), s.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(tc.patch)))
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", tc.patch, err, tc.want)
		}
	}
}

// TestRangeWithoutPoolCanChange: while a Site has no pool, a wrong range or block size can be put right, also with
// nodes in it, which keep the Site from being made again. Without pools, nodes may have podCIDRs of the range.
func TestRangeWithoutPoolCanChange(t *testing.T) {
	c := localAPIServer(t)
	pool := func(status metav1.ConditionStatus) []metav1.Condition {
		return []metav1.Condition{{Type: edgev1.SiteIPPoolReady, Status: status, Reason: "Test", LastTransitionTime: metav1.Now()}}
	}
	for name, tc := range map[string]struct {
		status edgev1.SiteStatus
		stays  bool
	}{
		"no-status": {edgev1.SiteStatus{}, true},
		"podcidrs":  {edgev1.SiteStatus{Conditions: []metav1.Condition{{Type: edgev1.SiteReady, Status: metav1.ConditionFalse, Reason: "Test", LastTransitionTime: metav1.Now()}}}, true},
		"waits":     {edgev1.SiteStatus{Conditions: pool(metav1.ConditionFalse)}, false},
		"has-pool":  {edgev1.SiteStatus{Conditions: pool(metav1.ConditionTrue), PodCIDR: "10.65.0.0/20", NodeCIDRMaskSize: ptr.To[int32](26)}, true},
		"lost-pool": {edgev1.SiteStatus{Conditions: pool(metav1.ConditionFalse), PodCIDR: "10.65.0.0/20", NodeCIDRMaskSize: ptr.To[int32](26)}, true},
	} {
		s := &edgev1.Site{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: edgev1.SiteSpec{PodCIDR: "10.65.0.0/20"}}
		if err := c.Create(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		s.Status = tc.status
		if err := c.Status().Update(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		for _, patch := range []string{`{"spec":{"nodeCIDRMaskSize":25}}`, `{"spec":{"podCIDR":"10.66.0.0/20"}}`, `{"spec":{"podCIDR":null}}`} {
			err := c.Patch(t.Context(), s.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(patch)), client.DryRunAll)
			if (err != nil) != tc.stays || err != nil && !strings.Contains(err.Error(), "cannot be changed") {
				t.Errorf("%s: %s: %v", name, patch, err)
			}
		}
	}
}
