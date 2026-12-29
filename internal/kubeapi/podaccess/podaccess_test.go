package podaccess

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/certificate"
	"k8s.io/client-go/util/keyutil"
	"k8s.io/utils/ptr"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
	"github.com/2youio/2k8s-edge/internal/kubeapi/sitelocal"
	"github.com/2youio/2k8s-edge/internal/pki"
)

var (
	slicesGVR    = discoveryv1.SchemeGroupVersion.WithResource("endpointslices")
	endpointsGVR = corev1.SchemeGroupVersion.WithResource("endpoints")
)

const kubeletID = "system:node:edge-1"

func node(site string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge-1", Labels: map[string]string{"topology.2you.io/site": site}},
		Spec: corev1.NodeSpec{PodCIDRs: []string{"10.1.0.0/24"}}}
}

// bases are the site filter on, off and not known yet.
func bases() map[string]cache.View {
	return map[string]cache.View{"in a site": sitelocal.Of(node("a")), "in none": sitelocal.Of(node("")), "unknown": sitelocal.View{}}
}

func testCA(t *testing.T) *pki.CA {
	t.Helper()
	ca, err := pki.NewCA("cluster", pki.AnyName)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

func access(t *testing.T, listen string) *Access {
	t.Helper()
	a, err := New(Config{Listen: listen, PKIDir: filepath.Join(t.TempDir(), "pki"), KubeletConfig: "none", Signer: "x", Roots: testCA(t).Pool(),
		Node: func() (string, error) { return "edge-1", nil }})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func apiSlice(namespace, service string, typ discoveryv1.AddressType, addrs ...string) *discoveryv1.EndpointSlice {
	s := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: service, ResourceVersion: "7",
		Labels: map[string]string{discoveryv1.LabelServiceName: service}}, AddressType: typ,
		Ports: []discoveryv1.EndpointPort{{Name: ptr.To("https"), Port: ptr.To[int32](6443), Protocol: ptr.To(corev1.ProtocolTCP)}}}
	for _, a := range addrs {
		s.Endpoints = append(s.Endpoints, discoveryv1.Endpoint{Addresses: []string{a}, Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}})
	}
	return s
}

func TestEndpointsOfTheAPI(t *testing.T) {
	a := access(t, DefaultListen)
	want := apiSlice("default", "kubernetes", discoveryv1.AddressTypeIPv4, "169.254.20.11")
	want.Ports[0].Port = ptr.To[int32](10550)
	eps := func(port int32, ips ...string) *corev1.Endpoints {
		e := &corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "kubernetes"}, Subsets: []corev1.EndpointSubset{{
			Ports: []corev1.EndpointPort{{Name: "https", Port: port, Protocol: corev1.ProtocolTCP}}}}}
		for _, ip := range ips {
			e.Subsets[0].Addresses = append(e.Subsets[0].Addresses, corev1.EndpointAddress{IP: ip})
		}
		return e
	}
	for name, base := range bases() {
		v := a.View(base)
		if !v.Covers(slicesGVR) || !v.Covers(endpointsGVR) || v.Covers(corev1.SchemeGroupVersion.WithResource("configmaps")) {
			t.Error("covers something else")
		}
		for _, addrs := range [][]string{{"192.0.2.1"}, {"192.0.2.1", "192.0.2.2"}, nil} {
			in := apiSlice("default", "kubernetes", discoveryv1.AddressTypeIPv4, addrs...)
			if got := v.Apply(in); !equality.Semantic.DeepEqual(got, want) {
				t.Errorf("%s: %+v", name, got)
			}
			if in.Ports[0].Port == want.Ports[0].Port || len(in.Endpoints) != len(addrs) {
				t.Error("the stored object was changed")
			}
		}
		if got := v.Apply(eps(6443, "192.0.2.1", "192.0.2.2")); !equality.Semantic.DeepEqual(got, eps(10550, "169.254.20.11")) {
			t.Errorf("%s: %+v", name, got)
		}
		// All else is as the site filter has it.
		for _, other := range []runtime.Object{
			apiSlice("apps", "kubernetes", discoveryv1.AddressTypeIPv4, "192.0.2.1"),
			apiSlice("default", "web", discoveryv1.AddressTypeIPv4, "192.0.2.1"),
			apiSlice("default", "kubernetes", discoveryv1.AddressTypeIPv6, "2001:db8::1"),
			eps(6443, "2001:db8::1"),
		} {
			if got := v.Apply(other); !equality.Semantic.DeepEqual(got, base.Apply(other)) {
				t.Errorf("%s: %+v became %+v", name, other, got)
			}
		}
		moved := apiSlice("default", "kubernetes", discoveryv1.AddressTypeIPv4, "192.0.2.9")
		moved.ResourceVersion = "8"
		if !v.Same(v.Apply(moved), want) {
			t.Errorf("%s: another apiserver is news to clients", name)
		}
	}
	none := a.View(sitelocal.View{}).Apply(&corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "kubernetes"}})
	if len(none.(*corev1.Endpoints).Subsets) != 0 {
		t.Errorf("made of nothing: %+v", none)
	}
	if access(t, "").View(sitelocal.View{}) != cache.View(sitelocal.View{}) {
		t.Error("turned off, something is changed")
	}
}

func TestTemplate(t *testing.T) {
	node := func() (string, error) { return "edge-1", nil }
	addr := netip.MustParseAddr(edgev1.PodAPIAddress)
	f := facts{serviceIPs: []net.IP{net.ParseIP("10.96.0.1")}, domain: "cluster.local", configRead: true}
	cr := template(node, addr, f)
	if cr.Subject.String() != "CN=system:node:edge-1,O=system:nodes" ||
		!slices.Equal(cr.DNSNames, []string{"kubernetes", "kubernetes.default", "kubernetes.default.svc", "kubernetes.default.svc.cluster.local"}) ||
		fmt.Sprint(cr.IPAddresses) != "[10.96.0.1 169.254.20.11]" || len(f.serviceIPs) != 1 {
		t.Errorf("%+v", cr)
	}
	f.domain = ""
	if cr := template(node, netip.MustParseAddr("169.254.1.1"), f); len(cr.DNSNames) != 3 || len(cr.IPAddresses) != 1 {
		t.Errorf("no domain and another address: %+v", cr)
	}
	if len(edgev1.APIServiceNames) != 3 {
		t.Error("the names were changed")
	}
	for name, f := range map[string]facts{"no Service": {configRead: true}, "no config": {serviceIPs: f.serviceIPs}} {
		if template(node, addr, f) != nil {
			t.Errorf("%s: asks for less than all", name)
		}
	}
	if template(func() (string, error) { return "", errors.New("no certificate") }, addr, f) != nil {
		t.Error("asks without a name")
	}
}

// fixed is a certificate manager with the certificate it is given.
type fixed struct {
	certificate.Manager
	cert *tls.Certificate
}

func (f *fixed) Current() *tls.Certificate { return f.cert }
func (*fixed) Start()                      {}
func (*fixed) Stop()                       {}

func issue(t *testing.T, ca *pki.CA) *tls.Certificate {
	t.Helper()
	cert, err := ca.NewLeaf(pki.Leaf{DNSNames: edgev1.APIServiceNames, IPs: []net.IP{net.ParseIP("10.96.0.1")}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// Without a certificate that pods trust there is none, not another one.
func TestOnlyWhatPodsTrust(t *testing.T) {
	ca := testCA(t)
	cfg := Config{Listen: DefaultListen, PKIDir: t.TempDir(), Signer: "x", Roots: ca.Pool()}
	start := func() *Access {
		t.Helper()
		a, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	update := func(s certificate.Store, cert *tls.Certificate) error {
		t.Helper()
		key, err := keyutil.MarshalPrivateKeyToPEM(cert.PrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.Update(pki.EncodeCerts(cert.Leaf), key)
		return err
	}
	none := func(when string) {
		t.Helper()
		if cert, err := start().certs.get(); cert != nil || !errors.Is(err, errNoCertificate) {
			t.Errorf("%s: %v %v", when, cert, err)
		}
	}
	none("at first")
	files, err := certificate.NewFileStore(storeName, cfg.PKIDir, cfg.PKIDir, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := update(files, issue(t, testCA(t))); err != nil {
		t.Fatal(err)
	}
	none("stored, of another CA")

	good := issue(t, ca)
	if err := update(files, good); err != nil {
		t.Fatal(err)
	}
	if cert, err := start().certs.get(); err != nil || !cert.Leaf.Equal(good.Leaf) {
		t.Errorf("the good one: %v", err)
	}

	// Expired, it is not served, but shown to whoever looks after the node.
	expired, err := ca.NewLeaf(pki.Leaf{DNSNames: edgev1.APIServiceNames}, -time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := update(files, expired); err != nil {
		t.Fatal(err)
	}
	none("expired")
	if cert, err := start().Certificate(); err != nil || !cert.Leaf.Equal(expired.Leaf) {
		t.Errorf("the expired one: %v", err)
	}
}

// Turned off, a start takes away what an earlier one left; failing, it tries again.
func TestRun(t *testing.T) {
	off := access(t, "")
	var ran []string
	off.link.run = func(_ context.Context, args ...string) error { ran = append(ran, strings.Join(args, " ")); return nil }
	off.Run(t.Context(), nil, nil, nil, nil)
	if !slices.Equal(ran, []string{"link del dummy-edge-api"}) || off.On() {
		t.Errorf("%q", ran)
	}

	a := access(t, DefaultListen)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	a.certs.manager = &fixed{}
	a.link.run = func(context.Context, ...string) error { stop(); return errors.New("no such module") }
	a.link.has = func(netip.Addr) bool { return false }
	a.Run(ctx, nil, nil, nil, nil) // returns with ctx
}

func TestFacts(t *testing.T) { synctest.Test(t, testFacts) }

func testFacts(t *testing.T) {
	reads, objs := 0, map[string]runtime.Object{}
	conf := filepath.Join(t.TempDir(), "config.yaml")
	s := &source{kubeletConfig: conf,
		node: func() (string, error) { return "edge-1", nil },
		stored: func(id cache.Identity, gvr schema.GroupVersionResource, namespace, name string) (runtime.Object, error) {
			reads++
			if o := objs[gvr.Resource+" "+namespace+"/"+name]; o != nil && id == kubeletID {
				return o, nil
			}
			return nil, errors.New("not stored")
		}}
	if f := s.get(); f.serviceIPs != nil || f.podCIDRs != nil || f.domain != "" {
		t.Fatalf("%+v", f)
	}
	objs["services default/kubernetes"] = &corev1.Service{Spec: corev1.ServiceSpec{ClusterIPs: []string{"10.96.0.1", "None"}}}
	objs["nodes /edge-1"] = node("")
	if err := os.WriteFile(conf, []byte("clusterDomain: cluster.local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	full := func(f facts) bool {
		return len(f.serviceIPs) == 1 && len(f.podCIDRs) == 1 && f.podCIDRs[0] == netip.MustParsePrefix("10.1.0.0/24") && f.domain == "cluster.local" && f.configRead
	}
	if s.get(); full(s.last) {
		t.Error("asked for again at once")
	}
	time.Sleep(factsRetry)
	if f := s.get(); !full(f) {
		t.Fatalf("%+v", f)
	}
	n := reads
	clear(objs)
	os.Remove(conf)
	if s.get(); reads != n {
		t.Error("read for every connection")
	}
	time.Sleep(factsTTL)
	if f := s.get(); reads == n || !full(f) {
		t.Errorf("forgotten what is not there now: %+v", f)
	}

	// Without a podCIDR the facts are complete, unless the node waits for one.
	objs["nodes /edge-1"] = &corev1.Node{Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: edgev1.TaintPodCIDRPending}}}}
	time.Sleep(factsTTL)
	s.get()
	n = reads
	time.Sleep(factsRetry)
	if s.get(); reads == n {
		t.Error("a podCIDR that comes is not looked for")
	}
	objs["nodes /edge-1"] = &corev1.Node{}
	time.Sleep(factsRetry)
	s.get()
	n = reads
	time.Sleep(factsRetry)
	if f := s.get(); reads != n || len(f.podCIDRs) > 0 {
		t.Errorf("read again each second for a podCIDR that is not needed: %+v", f)
	}
}

// routes is /proc/net/route of a node with Calico's and ptp's links, a bridge, two tunnels and,
// on eth0, the site's network. Its DHCP server gave a route of its own to the DNS server.
const routes = `Iface	Destination	Gateway 	Flags	RefCnt	Use	Metric	Mask		MTU	Window	IRTT
eth0	00000000	010200C0	0003	0	0	0	00000000	0	0	0
eth0	000200C0	00000000	0001	0	0	0	00FFFFFF	0	0	0
eth0	350200C0	00000000	0005	0	0	0	FFFFFFFF	0	0	0
cali1	0500010A	00000000	0005	0	0	0	FFFFFFFF	0	0	0
*	0000010A	00000000	0201	0	0	0	C0FFFFFF	0	0	0
*	0700010A	00000000	0205	0	0	0	FFFFFFFF	0	0	0
cni0	0000020A	00000000	0001	0	0	0	00FFFFFF	0	0	0
vxlan	0500030A	0500030A	0007	0	0	0	FFFFFFFF	0	0	0
wg0	0500080A	00000000	0005	0	0	0	FFFFFFFF	0	0	0
`

func TestPeers(t *testing.T) {
	p := peers{facts: func() facts { return facts{podCIDRs: []netip.Prefix{netip.MustParsePrefix("10.2.0.0/24")}} },
		own: func() ([]net.Addr, error) {
			return []net.Addr{&net.IPNet{IP: net.IPv4(192, 0, 2, 10), Mask: net.CIDRMask(24, 32)}}, nil
		},
		routes:   func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(routes)), nil },
		ethernet: func(name string) bool { return name != "wg0" }}
	for addr, want := range map[string]bool{
		"10.1.0.5": true, "10.2.0.9": true, "192.0.2.10": true, "127.0.0.1": true,
		"192.0.2.20": false, "192.0.2.1": false, "192.0.2.53": false, "10.1.0.6": false, "10.1.0.7": false, "10.3.0.5": false, "10.8.0.5": false, "198.51.100.1": false,
	} {
		if got := p.allowed(netip.MustParseAddr(addr)); got != want {
			t.Errorf("%s: %v", addr, got)
		}
	}
	p.routes = func() (io.ReadCloser, error) { return nil, os.ErrNotExist }
	if p.allowed(netip.MustParseAddr("10.1.0.5")) || !p.allowed(netip.MustParseAddr("10.2.0.9")) {
		t.Error("without a routing table")
	}
	if ownRoute(strings.NewReader("a b\nx zz 00000000 0001 0 0 0 zz\n"), netip.Addr{}) != "" {
		t.Error("nonsense is a route")
	}
}

func TestStrangersAreRefused(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	pod := false
	l := &listener{Listener: inner, allowed: func(netip.Addr) bool { mu.Lock(); defer mu.Unlock(); return pod }}
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := l.Accept()
		if err == nil {
			accepted <- c
		}
		close(accepted)
	}()
	dial := func() net.Conn {
		c, err := net.Dial("tcp", inner.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	stranger := dial()
	defer stranger.Close()
	_ = stranger.SetReadDeadline(time.Now().Add(10 * time.Second))
	if n, err := stranger.Read(make([]byte, 1)); n != 0 || err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("not closed: %v", err)
	}
	mu.Lock()
	pod = true
	mu.Unlock()
	defer dial().Close()
	if c := <-accepted; c == nil {
		t.Fatal("a pod was refused")
	} else {
		c.Close()
	}
	inner.Close()
	if _, err := l.Accept(); err == nil {
		t.Error("accepts when closed")
	}
}

func TestLink(t *testing.T) {
	var ran []string
	has, fail := false, ""
	l := link{has: func(netip.Addr) bool { return has }, run: func(_ context.Context, args ...string) error {
		cmd := strings.Join(args, " ")
		ran = append(ran, cmd)
		if cmd == fail || args[1] == "del" {
			return errors.New("no")
		}
		return nil
	}}
	addr := netip.MustParseAddr("169.254.20.11")
	want := []string{"link del dummy-edge-api", "link add dummy-edge-api type dummy", "addr add 169.254.20.11/32 dev dummy-edge-api", "link set dummy-edge-api up"}
	if err := l.ensure(t.Context(), addr); err != nil || !slices.Equal(ran, want) {
		t.Errorf("%v %q", err, ran)
	}
	fail = want[1]
	if err := l.ensure(t.Context(), addr); err == nil {
		t.Error("no dummy module, no error")
	}
	has, ran = true, nil
	if err := l.ensure(t.Context(), addr); err != nil || ran != nil {
		t.Errorf("%v %q", err, ran)
	}
	has = false
	if err := l.ensure(t.Context(), netip.MustParseAddr("127.0.0.1")); err != nil || ran != nil {
		t.Errorf("%v %q", err, ran)
	}
}

func TestLocalKeys(t *testing.T) {
	for _, c := range []struct{ doc, want string }{
		{`{"issuer":"https://x","jwks_uri":"https://192.0.2.1:6443/openid/v1/jwks"}`, `{"issuer":"https://x","jwks_uri":"https://kubernetes.default.svc/openid/v1/jwks"}`},
		{`{"jwks_uri":"https://[2001:db8::1]:6443/openid/v1/jwks"}`, `{"jwks_uri":"https://kubernetes.default.svc/openid/v1/jwks"}`},
		{`{"jwks_uri": "https://keys.example.com/openid/v1/jwks"}`, ""},
		{`{"jwks_uri": "https://192.0.2.1/keys"}`, ""},
		{`{"issuer": "https://x"}`, ""},
		{`nonsense`, ""},
	} {
		h := localKeys(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/.well-known/openid-configuration" && r.Header.Get("Accept-Encoding") != "" {
				t.Error("may be compressed")
			}
			_, _ = io.WriteString(w, c.doc)
		}))
		get := func(path string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.Header.Set("Accept-Encoding", "gzip")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w
		}
		want := c.want
		if want == "" {
			want = c.doc
		}
		if got := get("/.well-known/openid-configuration").Body.String(); got != want {
			t.Errorf("%s became %s", c.doc, got)
		}
		if got := get("/version").Body.String(); got != c.doc {
			t.Errorf("another path: %s", got)
		}
	}
	h := localKeys(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", http.StatusUnauthorized) }))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/.well-known/openid-configuration", nil))
	if w.Code != http.StatusUnauthorized || w.Body.String() != "no\n" {
		t.Errorf("a refusal: %d %s", w.Code, w.Body)
	}
}
