package sitesettings

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

func TestParse(t *testing.T) {
	full := `
pools: calico
podCIDR: 10.64.0.0/10
reservedCIDRs: [10.64.0.0/20, 10.65.0.0/16]
podCIDRMaskSize: 19
nodeCIDRMaskSize: 25
ipPool:
  vxlanMode: Always
  natOutgoing: true
`
	pfx := netip.MustParsePrefix
	for _, tc := range []struct {
		name, in string
		want     Settings
	}{
		{"all", full, Settings{Pools: true, PodCIDR: pfx("10.64.0.0/10"), Reserved: []netip.Prefix{pfx("10.64.0.0/20"), pfx("10.65.0.0/16")},
			PodCIDRMaskSize: 19, NodeCIDRMaskSize: 25, IPPool: IPPool{VXLANMode: "Always", NATOutgoing: ptr.To(true)}}},
		{"defaults", "pools: calico", Settings{Pools: true, PodCIDRMaskSize: 20, NodeCIDRMaskSize: 26}},
		{"no pools", "podCIDR: 10.64.0.0/10", Settings{PodCIDR: pfx("10.64.0.0/10"), PodCIDRMaskSize: 20, NodeCIDRMaskSize: 26}},
		{"empty", "", Settings{PodCIDRMaskSize: 20, NodeCIDRMaskSize: 26}},
	} {
		if got, err := Parse(map[string]string{edgev1.SiteSettingsKey: tc.in}); err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, %v, want %+v", tc.name, got, err, tc.want)
		}
	}
	for in, want := range map[string]string{
		"pool: calico":                                  `"pool"`,
		"pools: cilium":                                 "pools:",
		"podCIDR: berlin":                               "podCIDR:",
		"podCIDR: fd00::/48":                            "podCIDR:",
		"podCIDR: 10.64.0.1/10":                         "podCIDR:",
		"reservedCIDRs: [10.64.0.0/20, x]":              "reservedCIDRs:",
		"podCIDRMaskSize: 7":                            "podCIDRMaskSize:",
		"podCIDRMaskSize: 31":                           "podCIDRMaskSize:",
		"podCIDRMaskSize: big":                          "podCIDRMaskSize",
		"podCIDR: 10.64.0.0/22":                         "podCIDRMaskSize:",
		"nodeCIDRMaskSize: 19":                          "nodeCIDRMaskSize:",
		"nodeCIDRMaskSize: 31":                          "nodeCIDRMaskSize:",
		"{podCIDRMaskSize: 26, nodeCIDRMaskSize: 25}":   "nodeCIDRMaskSize:",
		"ipPool: {vxlanMode: On}":                       "ipPool.vxlanMode:",
		"ipPool: {ipipMode: On}":                        "ipPool.ipipMode:",
		"ipPool: {ipipMode: Always, vxlanMode: Always}": "both",
		"ipPool: {blockSize: 26}":                       `"blockSize"`,
		"{pools: calico, pools: calico}":                "pools",
		"- pools":                                       "array",
	} {
		if _, err := Parse(map[string]string{edgev1.SiteSettingsKey: in}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error with %s", in, err, want)
		}
	}
	if _, err := Parse(map[string]string{"site": "pools: calico"}); err == nil || !strings.Contains(err.Error(), `"site"`) {
		t.Errorf("unknown key: %v", err)
	}
}

func TestReader(t *testing.T) {
	var fail error
	gets := 0
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
		if gets++; fail != nil {
			return fail
		}
		return c.Get(ctx, k, o, opts...)
	}}).Build()
	clk := clocktesting.NewFakePassiveClock(time.Unix(0, 0))
	r := &Reader{Client: c, Clock: clk}
	get := func() Settings {
		t.Helper()
		clk.SetTime(clk.Now().Add(time.Minute))
		s, err := r.Get(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := get(); s.Pools || s.Invalid != "" {
		t.Fatalf("no ConfigMap: %+v", s)
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: edgev1.Namespace, Name: edgev1.SiteSettingsName},
		Data: map[string]string{edgev1.SiteSettingsKey: "pools: calico"}}
	if err := c.Create(t.Context(), cm); err != nil {
		t.Fatal(err)
	}
	if s, err := r.Get(t.Context()); err != nil || s.Pools || gets != 1 {
		t.Fatalf("read again at once: %+v, %v, %d times", s, err, gets)
	}
	if s := get(); !s.Pools || s.Invalid != "" {
		t.Fatalf("ConfigMap: %+v", s)
	}
	cm.Data[edgev1.SiteSettingsKey] = "pool: calico"
	if err := c.Update(t.Context(), cm); err != nil {
		t.Fatal(err)
	}
	if s := get(); !s.Pools || !strings.Contains(s.Invalid, `2k8s-edge/site-settings: `) || !strings.Contains(s.Invalid, `"pool"`) {
		t.Fatalf("wrong ConfigMap: %+v", s)
	}
	fail = apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "site-settings", errors.New("no"))
	if s := get(); !s.Pools || !strings.Contains(s.Invalid, "forbidden") {
		t.Fatalf("no right: %+v", s)
	}
	fail = errors.New("timeout")
	clk.SetTime(clk.Now().Add(time.Minute))
	if s, err := r.Get(t.Context()); err == nil {
		t.Fatalf("no answer: %+v", s)
	}
}
