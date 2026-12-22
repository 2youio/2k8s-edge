package apiservers

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"

	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"

	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

func finder(t *testing.T, port int32, hosts ...string) *Finder {
	t.Helper()
	s := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "kubernetes"},
		Ports: []discoveryv1.EndpointPort{{Name: ptr.To("https"), Port: &port}}}
	for _, h := range hosts {
		s.Endpoints = append(s.Endpoints, discoveryv1.Endpoint{Addresses: []string{h}})
	}
	f := Watch(t.Context(), fake.NewClientset(s))
	if !cache.WaitForCacheSync(t.Context().Done(), f.Synced) {
		t.Fatal("not read")
	}
	return f
}

func TestOwnFirst(t *testing.T) {
	f := finder(t, 6443, "10.0.0.1", "10.0.0.2", "10.0.0.3", "fd00::1")
	for own, want := range map[string]string{"10.0.0.2/8": "10.0.0.2:6443", "fd00::1/64": "[fd00::1]:6443"} {
		f.own = func() ([]net.Addr, error) {
			ip, n, err := net.ParseCIDR(own)
			return []net.Addr{&net.IPNet{IP: ip, Mask: n.Mask}}, err
		}
		seen := map[string]bool{}
		for range 50 {
			got := f.addresses()
			if len(got) != 4 || got[0] != want {
				t.Fatalf("on %s: %v", own, got)
			}
			seen[got[1]] = true
		}
		if len(seen) != 3 {
			t.Errorf("the others are not shuffled: %v", seen)
		}
	}
}

func TestDial(t *testing.T) {
	server := tunneltest.EchoServer(t)
	p := netip.MustParseAddrPort(server).Port()
	// The other two of the loopback refuse, or do not exist.
	c, err := finder(t, int32(p), "127.0.0.1", "127.0.0.2", "127.0.0.3").Dial(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	fixed := Fixed(server)
	if c, err = fixed.Dial(t.Context()); err != nil || !fixed.Synced() {
		t.Fatal(err)
	}
	c.Close()
	if _, err := finder(t, 1, "127.0.0.1").Dial(t.Context()); err == nil || !strings.Contains(err.Error(), "127.0.0.1:1") {
		t.Errorf("nobody there: %v", err)
	}
	if _, err := finder(t, 1).Dial(t.Context()); err == nil || !strings.Contains(err.Error(), "default/kubernetes") {
		t.Errorf("none known: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Watch(ctx, fake.NewClientset()).Dial(ctx); err == nil {
		t.Error("dialled before the first list")
	}
}

func TestNotReady(t *testing.T) {
	f := finder(t, 1, "10.0.0.1", "10.0.0.2")
	o, _, _ := f.informer.GetIndexer().GetByKey("default/kubernetes")
	s := o.(*discoveryv1.EndpointSlice).DeepCopy()
	s.Endpoints[0].Conditions.Ready = ptr.To(false)
	_ = f.informer.GetIndexer().Update(s)
	if got := f.addresses(); !slices.Equal(got, []string{"10.0.0.2:1"}) {
		t.Errorf("%v", got)
	}
	s = s.DeepCopy()
	s.Ports = nil
	_ = f.informer.GetIndexer().Update(s)
	if got := f.addresses(); len(got) > 0 {
		t.Errorf("without a port: %v", got)
	}
}
