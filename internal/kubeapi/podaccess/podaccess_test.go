package podaccess

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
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
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"

	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
	"github.com/2youio/2k8s-edge/internal/kubeapi/sitelocal"
	"github.com/2youio/2k8s-edge/internal/pki"
)

const (
	clusterCA = "-----BEGIN CERTIFICATE-----\nY2x1c3Rlcg==\n-----END CERTIFICATE-----"
	kubeletID = "system:node:edge-1"
	podID     = "system:serviceaccount:default:default"
)

func node(site string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge-1", Labels: map[string]string{"topology.2you.io/site": site}},
		Spec: corev1.NodeSpec{PodCIDRs: []string{"10.1.0.0/24"}}}
}

// bases are the site filter on, off and not known yet.
func bases() map[string]cache.View {
	return map[string]cache.View{"in a site": sitelocal.Of(node("a")), "in none": sitelocal.Of(node("")), "unknown": sitelocal.View{}}
}

func access(t *testing.T, listen string) *Access {
	t.Helper()
	a, err := New(Config{Listen: listen, PKIDir: filepath.Join(t.TempDir(), "pki"), KubeletConfig: "none",
		Node: func() (string, error) { return "edge-1", nil }})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func seenBy(v cache.View, id cache.Identity, gvr schema.GroupVersionResource) cache.View {
	return v.(cache.ByClient).For(id, gvr)
}

var (
	slicesGVR    = discoveryv1.SchemeGroupVersion.WithResource("endpointslices")
	endpointsGVR = corev1.SchemeGroupVersion.WithResource("endpoints")
)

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
		for _, id := range []cache.Identity{podID, kubeletID} {
			v := seenBy(a.View(base), id, slicesGVR)
			if seenBy(a.View(base), id, endpointsGVR) != v {
				t.Error("not the same for Endpoints")
			}
			for _, addrs := range [][]string{{"192.0.2.1"}, {"192.0.2.1", "192.0.2.2"}, nil} {
				in := apiSlice("default", "kubernetes", discoveryv1.AddressTypeIPv4, addrs...)
				if got := v.Apply(in); !equality.Semantic.DeepEqual(got, want) {
					t.Errorf("%s, %s: %+v", name, id, got)
				}
				if in.Ports[0].Port == want.Ports[0].Port || len(in.Endpoints) != len(addrs) {
					t.Error("the stored object was changed")
				}
			}
			if got := v.Apply(eps(6443, "192.0.2.1", "192.0.2.2")); !equality.Semantic.DeepEqual(got, eps(10550, "169.254.20.11")) {
				t.Errorf("%s, %s: %+v", name, id, got)
			}
			// All else is as the site filter has it.
			for _, other := range []*discoveryv1.EndpointSlice{
				apiSlice("apps", "kubernetes", discoveryv1.AddressTypeIPv4, "192.0.2.1"),
				apiSlice("default", "web", discoveryv1.AddressTypeIPv4, "192.0.2.1"),
				apiSlice("default", "kubernetes", discoveryv1.AddressTypeIPv6, "2001:db8::1"),
			} {
				if got := v.Apply(other); !equality.Semantic.DeepEqual(got, base.Apply(other)) {
					t.Errorf("%s, %s: %s/%s became %+v", name, id, other.Namespace, other.Name, got)
				}
			}
			moved := apiSlice("default", "kubernetes", discoveryv1.AddressTypeIPv4, "192.0.2.9")
			moved.ResourceVersion = "8"
			if !v.Same(v.Apply(moved), want) {
				t.Errorf("%s: another apiserver is news to clients", name)
			}
		}
	}
	if e := seenBy(a.View(bases()["in none"]), podID, endpointsGVR).Apply(eps(6443, "2001:db8::1")); !equality.Semantic.DeepEqual(e, eps(6443, "2001:db8::1")) {
		t.Errorf("IPv6: %+v", e)
	}
	if e := seenBy(a.View(sitelocal.View{}), podID, endpointsGVR).Apply(&corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "kubernetes"}}); len(e.(*corev1.Endpoints).Subsets) != 0 {
		t.Errorf("made of nothing: %+v", e)
	}
}

func TestOnlyTheKubeletSeesTheCA(t *testing.T) {
	a := access(t, DefaultListen)
	v := a.View(sitelocal.View{})
	cm := func(name string, data map[string]string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: name}, Data: data}
	}
	root := cm("kube-root-ca.crt", map[string]string{"ca.crt": clusterCA})
	got := seenBy(v, kubeletID, configMaps).Apply(root).(*corev1.ConfigMap).Data["ca.crt"]
	own := string(pki.EncodeCerts(a.ca.Cert))
	if got != clusterCA+"\n"+own {
		t.Errorf("ca.crt %q", got)
	}
	if root.Data["ca.crt"] != clusterCA {
		t.Error("the stored object was changed")
	}
	if !seenBy(v, kubeletID, configMaps).Covers(configMaps) || seenBy(v, podID, configMaps) != nil || seenBy(v, kubeletID, corev1.SchemeGroupVersion.WithResource("pods")) != nil {
		t.Error("ConfigMaps must be covered for the kubelet alone")
	}
	for _, same := range []*corev1.ConfigMap{cm("app", map[string]string{"ca.crt": clusterCA}), cm("kube-root-ca.crt", map[string]string{"other": "x"})} {
		if got := seenBy(v, kubeletID, configMaps).Apply(same); got != runtime.Object(same) {
			t.Errorf("%s became %+v", same.Name, got)
		}
	}
	if seenBy(a.View(sitelocal.Of(node("a"))), kubeletID, configMaps) != seenBy(v, kubeletID, configMaps) {
		t.Error("another site changes the kubelet's ConfigMaps")
	}
	if access(t, "").View(sitelocal.View{}) != cache.View(sitelocal.View{}) {
		t.Error("turned off, something is changed")
	}
}

func TestCAStaysOnTheNode(t *testing.T) {
	a := access(t, DefaultListen)
	again, err := New(a.cfg)
	if err != nil || !again.ca.Cert.Equal(a.ca.Cert) {
		t.Fatalf("another CA after a restart: %v", err)
	}
	if st, err := os.Stat(filepath.Join(a.cfg.PKIDir, "pods-ca.key")); err != nil || st.Mode() != 0o600 {
		t.Errorf("the key: %v %v", st, err)
	}
	// A CA of no use is replaced.
	damaged := access(t, DefaultListen)
	first := damaged.ca.Cert
	if err := os.Remove(filepath.Join(damaged.cfg.PKIDir, "pods-ca.key")); err != nil {
		t.Fatal(err)
	}
	if damaged, err = New(damaged.cfg); err != nil || damaged.ca.Cert.Equal(first) {
		t.Errorf("without its key: %v", err)
	}
	// One that cannot be read now stays.
	key := filepath.Join(damaged.cfg.PKIDir, "pods-ca.key")
	if err := errors.Join(os.Remove(key), os.Mkdir(key, 0o700)); err != nil {
		t.Fatal(err)
	}
	if _, err := New(damaged.cfg); err == nil {
		t.Error("with a key that cannot be read")
	}
	if _, err := os.Stat(filepath.Join(damaged.cfg.PKIDir, "pods-ca.crt")); err != nil {
		t.Errorf("the certificate is gone: %v", err)
	}
	other := access(t, DefaultListen)
	cs := &certs{ca: a.ca, facts: func() facts { return facts{} }}
	cert, err := cs.get()
	if err != nil {
		t.Fatal(err)
	}
	for whose, pool := range map[string]*x509.CertPool{"its own": a.ca.Pool(), "another node's": other.ca.Pool()} {
		_, err := cert.Leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: "kubernetes.default.svc"})
		if (err == nil) != (whose == "its own") {
			t.Errorf("to %s pods: %v", whose, err)
		}
	}
}

func TestCertificate(t *testing.T) {
	a := access(t, DefaultListen)
	f := facts{}
	cs := &certs{ca: a.ca, facts: func() facts { return f }}
	get := func() *tls.Certificate {
		t.Helper()
		c, err := cs.get()
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	first := get()
	if first.Leaf.VerifyHostname("kubernetes.default.svc") != nil || get() != first {
		t.Error("before the Service is known")
	}
	f = facts{serviceIPs: []net.IP{net.ParseIP("10.96.0.1")}, domain: "cluster.local"}
	full := get()
	for _, name := range []string{"kubernetes", "kubernetes.default", "kubernetes.default.svc", "kubernetes.default.svc.cluster.local", "10.96.0.1"} {
		if err := full.Leaf.VerifyHostname(name); err != nil {
			t.Error(err)
		}
	}
	f = facts{serviceIPs: []net.IP{net.IPv4(10, 96, 0, 1)}, domain: "cluster.local"}
	if get() != full {
		t.Error("made anew for the same names")
	}
	full.Leaf.NotBefore = time.Now().Add(time.Hour)
	if get() == full {
		t.Error("the clock went back to before the certificate")
	}
	cs.cur.Leaf.NotBefore, cs.cur.Leaf.NotAfter = time.Now().Add(-pki.LeafTTL), time.Now().Add(pki.LeafTTL/4)
	if c := cs.cur; get() == c {
		t.Error("not renewed")
	}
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
		return len(f.serviceIPs) == 1 && len(f.podCIDRs) == 1 && f.podCIDRs[0] == netip.MustParsePrefix("10.1.0.0/24") && f.domain == "cluster.local"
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

// Turned off, a start takes away what an earlier one left; failing, it tries again.
func TestRun(t *testing.T) {
	off := access(t, "")
	var ran []string
	off.link.run = func(_ context.Context, args ...string) error { ran = append(ran, strings.Join(args, " ")); return nil }
	off.Run(t.Context(), nil, nil, nil)
	if !slices.Equal(ran, []string{"link del dummy-edge-api"}) {
		t.Errorf("%q", ran)
	}

	a := access(t, "127.0.0.1:1")
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	a.link.run = func(context.Context, ...string) error { stop(); return errors.New("no such module") }
	a.link.has = func(netip.Addr) bool { return false }
	a.listen = netip.MustParseAddrPort(DefaultListen)
	a.Run(ctx, nil, nil, nil) // returns with ctx
}

func TestKeepCA(t *testing.T) {
	a := access(t, DefaultListen)
	own := string(pki.EncodeCerts(a.ca.Cert))
	var got []byte
	h := a.KeepCA(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got, _ = io.ReadAll(r.Body) }))
	cm := &corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, Data: map[string]string{"ca.crt": clusterCA + "\n" + own}}
	protobuf, err := cm.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	asJSON, err := json.Marshal(cm)
	if err != nil {
		t.Fatal(err)
	}
	const path = "/api/v1/namespaces/apps/configmaps/kube-root-ca.crt"
	request := func(method, path string, body io.Reader) *http.Request {
		r := httptest.NewRequest(method, path, body)
		r.Header.Set("Authorization", "Bearer t")
		return r
	}
	send := func(method, path string, body []byte) int {
		got = nil
		w := httptest.NewRecorder()
		r := request(method, path, bytes.NewReader(body))
		if bytes.HasPrefix(body, []byte("data:")) {
			r.Header.Set("Content-Type", "application/apply-patch+yaml")
		}
		h.ServeHTTP(w, r)
		return w.Code
	}
	escape := strings.NewReplacer("+", `\u002B`, "/", `\/`, "M", `\u004d`)
	var folded strings.Builder // in YAML's double quotes a line may go on in the next
	for _, line := range strings.Split(strings.TrimSpace(own), "\n") {
		folded.WriteString(line[:len(line)/2] + "\\\n    " + line[len(line)/2:] + "\\n")
	}
	for _, body := range [][]byte{protobuf, asJSON,
		[]byte(`{"data":{"ca.crt":"` + escape.Replace(strings.ReplaceAll(own, "\n", `\n`)) + `"}}`),
		[]byte(`[{"op":"add","path":"/binaryData","value":{"x":"` + base64.StdEncoding.EncodeToString([]byte(own)) + `"}}]`),
		[]byte("data:\n  ca.crt: \"" + folded.String() + "\"\n"),
	} {
		for _, method := range []string{http.MethodPut, http.MethodPost, http.MethodPatch} {
			if code := send(method, path, body); code != http.StatusForbidden || got != nil {
				t.Errorf("%s: %d, passed on %d bytes", method, code, len(got))
			}
		}
	}
	if code := send(http.MethodPut, path, bytes.Repeat([]byte("x"), maxBody+1)); code != http.StatusRequestEntityTooLarge || got != nil {
		t.Errorf("a body over the limit: %d", code)
	}
	for _, body := range [][]byte{[]byte(clusterCA), []byte(`{"data":{"a":"b"},"n":1}`)} {
		if code := send(http.MethodPut, path, body); code != http.StatusOK || !bytes.Equal(got, body) {
			t.Errorf("%d, passed on %d of %d bytes", code, len(got), len(body))
		}
	}
	for path, own := range map[string]bool{
		"/api/v1/namespaces/apps/configmaps": true, "/api/v1//namespaces/apps//configmaps/a/": true, "/api/v1/configmaps": true,
		"/api/v1/namespaces/apps/secrets": false, "/api/v1/namespaces/configmaps/pods/p/exec": false, "/api/v1/namespaces/configmaps": false,
	} {
		if code := send(http.MethodPost, path, asJSON); (code == http.StatusForbidden) != own {
			t.Errorf("%s: %d", path, code)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, request(http.MethodPut, path, io.MultiReader(strings.NewReader("x"), iotest.ErrReader(io.ErrUnexpectedEOF))))
	if w.Code != http.StatusBadRequest {
		t.Errorf("a broken body: %d", w.Code)
	}

	// Bodies wait for each other, and one without credentials is not even read.
	synctest.Test(t, func(t *testing.T) {
		var passed atomic.Int32
		h := a.KeepCA(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			passed.Add(1)
			time.Sleep(time.Second)
		}))
		post := func(from, n int) {
			for range n {
				r := request(http.MethodPost, path, strings.NewReader("{}"))
				r.RemoteAddr = fmt.Sprintf("10.1.0.%d:1234", from)
				go h.ServeHTTP(httptest.NewRecorder(), r)
			}
			synctest.Wait()
		}
		post(1, maxWritesOfOne+1)
		if n := passed.Load(); n != maxWritesOfOne {
			t.Errorf("%d at a time of one pod", n)
		}
		time.Sleep(3 * time.Second)
		passed.Store(0)
		for from := range maxWrites/maxWritesOfOne + 1 {
			post(from, maxWritesOfOne)
		}
		if n := passed.Load(); n != maxWrites {
			t.Errorf("%d at a time", n)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, request(http.MethodPost, path, iotest.ErrReader(io.ErrUnexpectedEOF)).WithContext(ctx))
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("one that did not get its turn: %d", w.Code)
		}
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, path, iotest.ErrReader(io.ErrUnexpectedEOF)))
		time.Sleep(3 * time.Second)
		if n := passed.Load(); n != maxWrites+maxWritesOfOne+1 {
			t.Errorf("%d in the end", n)
		}
	})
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
	h := localKeys(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cache.WriteStatus(w, r, apierrors.NewUnauthorized("no"))
	}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/.well-known/openid-configuration", nil))
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), `"kind":"Status"`) {
		t.Errorf("a refusal: %d %s", w.Code, w.Body)
	}
}
