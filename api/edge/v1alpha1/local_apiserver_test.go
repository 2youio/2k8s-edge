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

// TestRangeStays: a kube-apiserver compares a new spec with the status that is there, also when the
// request has no status, or another one.
func TestRangeStays(t *testing.T) {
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
