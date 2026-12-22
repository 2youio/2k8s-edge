package hub

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilproxy "k8s.io/apimachinery/pkg/util/proxy"
	"k8s.io/apiserver/pkg/server/egressselector"
	apiproxy "k8s.io/apiserver/pkg/util/proxy"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/transport"
	"k8s.io/client-go/transport/spdy"
	"k8s.io/streaming/pkg/httpstream/wsstream"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

func edgeNode(name string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge}}}
}

// coreNode is a node that is no 2k8s-edge one, whose kubelet listens on addr.
func coreNode(t *testing.T, name, addr string) *corev1.Node {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeHostName, Address: name}, {Type: corev1.NodeInternalIP, Address: host}}
	if _, err := fmt.Sscan(port, &n.Status.DaemonEndpoints.KubeletEndpoint.Port); err != nil {
		t.Fatal(err)
	}
	return n
}

// joinEdge runs an edge's real tunnel client, in front of a kubelet, until the test ends.
func joinEdge(t *testing.T, p *pki, th *testHub, node, kubelet string) {
	t.Helper()
	c := p.nodeCert(t, node)
	cl := tunnel.NewClient(tunnel.ClientConfig{
		Dial:     tunnel.DialOptions{URL: th.url(), TLSConfig: tlsClient(p, &c)},
		Handlers: map[string]tunnel.StreamHandler{tunnel.TargetKubelet: tunnel.ToLocal(kubelet)},
		Logger:   quiet,
	})
	go cl.Run(t.Context())
	eventually(t, func() bool { return th.role(node) == roleHolder })
}

// apiserver stands in for a core node's kube-apiserver, built from its own egress, transport
// and streaming code. A path is /<node>:<port>/<kubelet path>.
type apiserver struct {
	*httptest.Server
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

func watchNodes(t *testing.T, nodes ...runtime.Object) *NodeWatch {
	t.Helper()
	return WatchNodes(t.Context(), fake.NewClientset(nodes...), virtualRange)
}

func startEgress(t *testing.T, p *pki, th *testHub, nodes ...runtime.Object) *apiserver {
	t.Helper()
	sock := tunneltest.SocketPath(t)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	watch := watchNodes(t, nodes...)
	go func() { _ = th.ServeEgress(ln, watch) }()

	// The file the installer writes, with this socket.
	b, err := os.ReadFile("../../deploy/presets/k3s/egress-selector.yaml")
	if err != nil {
		t.Fatal(err)
	}
	b = bytes.ReplaceAll(b, []byte("/var/lib/2k8s-hub/egress.sock"), []byte(sock))
	cfg, err := egressselector.ReadEgressSelectorConfiguration(tunneltest.Write(t, t.TempDir(), "egress.yaml", b))
	if err != nil {
		t.Fatal(err)
	}
	if errs := egressselector.ValidateEgressSelectorConfiguration(cfg); len(errs) > 0 {
		t.Fatal(errs)
	}
	es, err := egressselector.NewEgressSelector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dial, err := es.Lookup(egressselector.Cluster.AsNetworkContext())
	if err != nil {
		t.Fatal(err)
	}
	return startAPIServer(t, p, dial)
}

// startAPIServer starts one that reaches the kubelets with dial.
func startAPIServer(t *testing.T, p *pki, dial func(context.Context, string, string) (net.Conn, error)) *apiserver {
	t.Helper()
	cert := p.clusterCA.Issue(t, tunneltest.Leaf{CN: apiserverUser, Orgs: []string{"system:masters"}})
	tr, err := transport.New(&transport.Config{DialHolder: &transport.DialHolder{Dial: dial},
		TLS: transport.TLSConfig{CAData: p.clusterCA.PEM, CertData: cert.CertPEM, KeyData: cert.KeyPEM}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		node, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		loc := &url.URL{Scheme: "https", Host: node, Path: "/" + path, RawQuery: r.URL.RawQuery}
		h := utilproxy.NewUpgradeAwareHandler(loc, tr, false, false, errorText{})
		h.UseLocationHost = true
		apiproxy.NewTranslatingHandler(h,
			apiproxy.NewStreamTranslatorHandler(loc, tr, 0, apiproxy.Options{Stdin: true, Stdout: true, Stderr: true}),
			wsstream.IsWebSocketRequestWithStreamCloseProtocol).ServeHTTP(w, r)
	}))
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	return &apiserver{Server: srv, dial: dial}
}

type errorText struct{}

func (errorText) Error(w http.ResponseWriter, _ *http.Request, err error) {
	http.Error(w, err.Error(), http.StatusBadGateway)
}

func (a *apiserver) url(path string) *url.URL {
	u, err := url.Parse(a.URL + "/" + path)
	if err != nil {
		panic(err)
	}
	return u
}

func (a *apiserver) get(t *testing.T, path string) (int, string) {
	t.Helper()
	resp, err := http.Get(a.url(path).String())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// logs follows a node's logs; the lines end with an error once the stream does.
func (a *apiserver) logs(t *testing.T, node string) *bufio.Scanner {
	t.Helper()
	resp, err := http.Get(a.url(node + ":10250/containerLogs?follow=true").String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	sc := bufio.NewScanner(resp.Body)
	readLines(t, sc, 3)
	return sc
}

func tells(err error, reason string) bool { return err != nil && strings.Contains(err.Error(), reason) }

func readLines(t *testing.T, sc *bufio.Scanner, n int) {
	t.Helper()
	for range n {
		if !sc.Scan() || !strings.HasPrefix(sc.Text(), "line ") {
			t.Fatalf("got %q, %v", sc.Text(), sc.Err())
		}
	}
}

type execSession struct {
	in   *io.PipeWriter
	out  *io.PipeReader
	errb bytes.Buffer
	done chan error
}

// exec starts a session with kubectl's own client.
func (a *apiserver) exec(t *testing.T, node string, websocket bool) *execSession {
	t.Helper()
	cfg, u := &rest.Config{Host: a.URL}, a.url(node+":10250/exec")
	ex, err := remotecommand.NewSPDYExecutor(cfg, "POST", u)
	if websocket {
		ex, err = remotecommand.NewWebSocketExecutor(cfg, "GET", u.String())
	}
	if err != nil {
		t.Fatal(err)
	}
	s := &execSession{done: make(chan error, 1)}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s.in, s.out = inW, outR
	go func() {
		err := ex.StreamWithContext(t.Context(), remotecommand.StreamOptions{Stdin: inR, Stdout: outW, Stderr: &s.errb})
		outW.CloseWithError(io.EOF)
		s.done <- err
	}()
	return s
}

// say sends a line and expects it back.
func (s *execSession) say(t *testing.T, line string) {
	t.Helper()
	timeout := time.AfterFunc(10*time.Second, func() { s.out.CloseWithError(os.ErrDeadlineExceeded) })
	defer timeout.Stop()
	if _, err := io.WriteString(s.in, line); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, len(line))
	if _, err := io.ReadFull(s.out, b); err != nil || string(b) != line {
		t.Fatalf("said %q, got %q, %v", line, b, err)
	}
}

func (s *execSession) end(t *testing.T) {
	t.Helper()
	s.in.Close()
	if err := <-s.done; err != nil {
		t.Fatal(err)
	}
}

func TestExecAndLogs(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	api := startEgress(t, p, a, edgeNode("edge-1"))
	joinEdge(t, p, a, "edge-1", fakeKubelet(t, p, "edge-1"))
	for _, websocket := range []bool{false, true} {
		t.Run(fmt.Sprintf("websocket=%v", websocket), func(t *testing.T) {
			s := api.exec(t, "edge-1", websocket)
			s.say(t, "one\n")
			if metric(a.m.StreamsOpen.WithLabelValues("core_to_edge")) == 0 || metric(a.m.EgressOpen.WithLabelValues(targetEdge)) == 0 {
				t.Error("open stream not counted")
			}
			s.say(t, "two\n")
			s.end(t)
			if s.errb.String() != "err" {
				t.Errorf("stderr %q", s.errb.String())
			}
		})
	}
	readLines(t, api.logs(t, "edge-1"), 50)
	if metric(a.m.Bytes.WithLabelValues("up")) == 0 || metric(a.m.EgressConnects.WithLabelValues(targetEdge, resultOK)) < 3 {
		t.Error("streams not counted")
	}
}

func TestPortForward(t *testing.T) {
	p := newPKI(t)
	a, b := startHub(t, p, "core-a", hubOpts{}), startHub(t, p, "core-b", hubOpts{})
	mesh(a, b)
	api := startEgress(t, p, a, edgeNode("edge-1"))
	joinEdge(t, p, b, "edge-1", fakeKubelet(t, p, "edge-1")) // held by the other hub
	eventually(t, holderIs(a, "edge-1", "core-b"))
	eventually(t, func() bool { return a.peerSession("core-b") != nil })

	tr, up, err := spdy.RoundTripperFor(&rest.Config{Host: api.URL})
	if err != nil {
		t.Fatal(err)
	}
	stop, ready, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	fw, err := portforward.New(spdy.NewDialer(up, &http.Client{Transport: tr}, "POST", api.url("edge-1:10250/portForward")),
		[]string{"0:80"}, stop, ready, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	go func() { done <- fw.ForwardPorts() }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err)
	}
	ports, err := fw.GetPorts()
	if err != nil {
		t.Fatal(err)
	}
	const each = 50 << 20
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", ports[0].Local))
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			sent, got := sha256.New(), sha256.New()
			go func() {
				_, _ = io.CopyN(io.MultiWriter(c, sent), rand.NewChaCha8([32]byte{byte(i)}), each)
				_ = c.(*net.TCPConn).CloseWrite()
			}()
			if n, err := io.Copy(got, c); err != nil || n != each || !bytes.Equal(got.Sum(nil), sent.Sum(nil)) {
				t.Errorf("connection %d: %d bytes back, %v", i, n, err)
			}
		})
	}
	wg.Wait()
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if metric(a.m.PeerForwards.WithLabelValues("out")) == 0 || metric(a.m.Bytes.WithLabelValues("up")) < 2*each {
		t.Error("forwarded stream not counted")
	}
}

func TestEgressRefusals(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	otherPort := edgeNode("edge-4")
	otherPort.Status.DaemonEndpoints.KubeletEndpoint.Port = 10350
	api := startEgress(t, p, a, edgeNode("edge-1"), edgeNode("edge-2"), edgeNode("edge-3"), otherPort)
	joinEdge(t, p, a, "edge-1", fakeKubelet(t, p, "edge-1"))
	joinEdge(t, p, a, "edge-3", tunneltest.FreeAddr(t)) // whose kubelet is down
	for _, c := range []struct{ target, result, want string }{
		{"edge-2:10250", resultNoTunnel, "edge node edge-2 has no tunnel to 2k8s-hub"},
		{"edge-1:22", resultRefused, "only the kubelet's, 10250, can be reached"},
		{"EDGE-1:22", resultRefused, "only the kubelet's, 10250, can be reached"},
		{"edge-3:10250", resultFailed, "connection refused"},
		{"edge-4:10250", resultRefused, "only the kubelet's, 10350, can be reached"},
		{"edge-4:10350", resultNoTunnel, "edge node edge-4 has no tunnel to 2k8s-hub"},
	} {
		began := time.Now()
		code, body := api.get(t, c.target+"/metrics/resource")
		if code != http.StatusBadGateway || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %q", c.target, code, body)
		}
		if d := time.Since(began); d > 4*time.Second {
			t.Errorf("%s took %s", c.target, d)
		}
		if metric(a.m.EgressConnects.WithLabelValues(targetEdge, c.result)) == 0 {
			t.Errorf("%s not counted as %s", c.target, c.result)
		}
	}
	if s := api.exec(t, "edge-2", true); !tells(<-s.done, "has no tunnel") {
		t.Error("exec does not tell why")
	}
}

func TestEgressDialsOthersDirectly(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	kubelet := fakeKubelet(t, p, "core-b")
	_, port, _ := net.SplitHostPort(kubelet)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hook") }))
	t.Cleanup(web.Close)
	api := startEgress(t, p, a, coreNode(t, "core-b", kubelet))

	if code, body := api.get(t, "core-b:"+port+"/metrics/resource"); code != http.StatusOK || body != "node core-b\n" {
		t.Errorf("another node by name: %d %q", code, body)
	}
	_, webPort, _ := net.SplitHostPort(web.Listener.Addr().String())
	for _, host := range []string{"127.0.0.1", "localhost"} { // a pod or service, and a webhook's URL
		tr := &http.Transport{DialContext: api.dial, DisableKeepAlives: true}
		resp, err := (&http.Client{Transport: tr}).Get("http://" + net.JoinHostPort(host, webPort))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(b) != "hook" {
			t.Errorf("%s: %q", host, b)
		}
	}
	if _, err := api.dial(t.Context(), "tcp", tunneltest.FreeAddr(t)); !tells(err, "connection refused") {
		t.Errorf("a closed port: %v", err)
	}
	if metric(a.m.EgressConnects.WithLabelValues(targetDirect, resultOK)) != 3 ||
		metric(a.m.EgressConnects.WithLabelValues(targetDirect, resultFailed)) != 1 {
		t.Error("direct dials not counted")
	}
	eventually(t, func() bool { return metric(a.m.EgressOpen.WithLabelValues(targetDirect)) <= 1 }) // the kubelet's is kept alive
}

// The check of the cluster goes by how the apiserver dials the kubelet of the hub's own node.
func TestOwnKubeletDialled(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	kubelet := fakeKubelet(t, p, "core-a")
	_, port, _ := net.SplitHostPort(kubelet)
	other := fakeKubelet(t, p, "core-b")
	_, otherPort, _ := net.SplitHostPort(other)
	core := []runtime.Object{coreNode(t, "core-a", kubelet), coreNode(t, "core-b", other)}
	if _, err := startProxy(t, p, a, core...)(metricsUser, "https://core-a:"+port+"/metrics/resource"); err != nil {
		t.Fatal(err)
	}
	api := startEgress(t, p, a, core...)
	for _, c := range []struct{ target, want string }{
		{"core-b:" + otherPort, ""}, // nor did the proxy's client count
		{"core-a:" + otherPort, ""},
		{kubelet, "127.0.0.1"},
		{"core-a:" + port, "core-a"},
	} {
		if conn, err := api.dial(t.Context(), "tcp", c.target); err == nil {
			conn.Close()
		}
		if got := a.OwnKubeletDialled(); got != c.want {
			t.Errorf("after %s: %q, not %q", c.target, got, c.want)
		}
	}
}

// The kubelet, not the hub, tells who may use it.
func TestKubeletWantsTheApiserversCertificate(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	api := startEgress(t, p, a, edgeNode("edge-1"))
	joinEdge(t, p, a, "edge-1", fakeKubelet(t, p, "edge-1"))
	tr := &http.Transport{DialContext: api.dial, TLSClientConfig: &tls.Config{RootCAs: p.clusterCA.Pool()}}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr}).Get("https://edge-1:10250/metrics/resource")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous: %s", resp.Status)
	}
}

func TestBadConnects(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	nodes := watchNodes(t, edgeNode("edge-1"))
	for req, want := range map[string]string{
		"GET / HTTP/1.1\r\nHost: x\r\n\r\n":                     "405",
		"nonsense\r\n\r\n":                                      "400",
		"CONNECT edge-1 HTTP/1.1\r\nHost: x\r\n\r\n":            "400",
		"CONNECT edge-1:10250 HTTP/1.1\r\nHost: x\r\n\r\nearly": "400",
	} {
		c, s := net.Pipe()
		go (&egress{h: a.Hub, nodes: nodes}).serveConn(s)
		go func() { _, _ = io.WriteString(c, req) }()
		line, _ := bufio.NewReader(c).ReadString('\n')
		if !strings.HasPrefix(line, "HTTP/1.1 "+want+" ") {
			t.Errorf("%q: %q", req, line)
		}
		c.Close()
	}
	c, s := net.Pipe()
	c.Close()
	(&egress{h: a.Hub, nodes: nodes}).serveConn(s) // a health check, say
	if metric(a.m.EgressConnects.WithLabelValues(targetNone, resultRefused)) != 4 {
		t.Error("refusals not counted, or no request counted as one")
	}
}

func TestNodesNotReadYet(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w := WatchNodes(ctx, fake.NewClientset(), netip.Prefix{})
	if _, err := w.get(ctx, "edge-1"); err == nil {
		t.Error("a node known before the first list")
	}
}

func TestReasonStaysInTheStatusLine(t *testing.T) {
	c, s := net.Pipe()
	defer c.Close()
	go func() { _ = respond(s, http.StatusBadGateway, "two\r\nlines") }()
	if line, _ := bufio.NewReader(c).ReadString('\n'); line != "HTTP/1.1 502 two  lines\r\n" {
		t.Errorf("status line %q", line)
	}
}

// startProxy serves metrics-server's proxy; the returned func gets a URL through it as user,
// the way metrics-server's client-go transport does with HTTPS_PROXY.
func startProxy(t *testing.T, p *pki, th *testHub, nodes ...runtime.Object) (get func(user, url string) (string, error)) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	watch, serving := watchNodes(t, nodes...), p.serverTLS(t, "hub")
	go func() { _ = th.ServeKubeletProxy(ln, serving, watch, metricsUser) }()
	return func(user, target string) (string, error) {
		cfg := &rest.Config{
			Proxy:           http.ProxyURL(&url.URL{Scheme: "https", Host: ln.Addr().String()}),
			TLSClientConfig: rest.TLSClientConfig{CAData: bytes.Join([][]byte{p.clusterCA.PEM, p.hubCA.PEM}, nil)},
		}
		if user != "" {
			c := p.clusterCA.Issue(t, tunneltest.Leaf{CN: user, Orgs: []string{"system:nodes"}})
			cfg.CertData, cfg.KeyData = c.CertPEM, c.KeyPEM
		}
		cl, err := rest.HTTPClientFor(cfg)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := cl.Get(target)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return resp.Status + " " + string(b), err
	}
}

func TestKubeletProxy(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	coreKubelet := fakeKubelet(t, p, "core-b")
	_, corePort, _ := net.SplitHostPort(coreKubelet)
	get := startProxy(t, p, a, edgeNode("edge-1"), coreNode(t, "core-b", coreKubelet))
	joinEdge(t, p, a, "edge-1", fakeKubelet(t, p, "edge-1"))
	for _, c := range []struct{ user, url, want, wantErr string }{
		{metricsUser, "https://edge-1:10250/metrics/resource", "200 OK node edge-1\n", ""},
		{metricsUser, "https://core-b:" + corePort + "/metrics/resource", "200 OK node core-b\n", ""},
		{metricsUser, "https://edge-1:22/", "", "only the kubelet's"},
		{metricsUser, "https://core-b:22/", "", "only the kubelet's"},
		{metricsUser, "https://" + coreKubelet + "/", "", "is not a node"},
		{metricsUser, "https://localhost:10250/", "", "is not a node"},
		{"system:node:edge-1", "https://edge-1:10250/metrics/resource", "", "may not use this proxy"},
		{"", "https://edge-1:10250/metrics/resource", "", "certificate"},
	} {
		got, err := get(c.user, c.url)
		if got != c.want || (c.wantErr == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%q to %s: %q, %v", c.user, c.url, got, err)
		}
	}
	if a.ServeKubeletProxy(nil, nil, nil, "") == nil {
		t.Error("a proxy for everyone")
	}
}

// drain drains th over d; the returned channel yields how long that took.
func drain(th *testHub, d time.Duration) <-chan time.Duration {
	took := make(chan time.Duration, 1)
	began := time.Now()
	go func() { th.Drain(context.Background(), d); took <- time.Since(began) }()
	return took
}

func TestDrainLetsStreamsEnd(t *testing.T) {
	for _, c := range []struct{ held, stops string }{{"core-a", "core-a"}, {"core-b", "core-a"}, {"core-b", "core-b"}} {
		held, stops := c.held, c.stops
		t.Run(fmt.Sprintf("held by %s, %s stops", held, stops), func(t *testing.T) {
			p := newPKI(t)
			hubs := map[string]*testHub{"core-a": startHub(t, p, "core-a", hubOpts{}), "core-b": startHub(t, p, "core-b", hubOpts{})}
			a := hubs["core-a"]
			mesh(a, hubs["core-b"])
			api := startEgress(t, p, a, edgeNode("edge-1"))
			eventually(t, func() bool { return a.peerSession("core-b") != nil })
			var idle []func() bool
			for _, n := range []string{"idle-1", "idle-2"} {
				idle = append(idle, nodeEdge(t, p, hubs[stops], n).IsClosed)
			}
			joinEdge(t, p, hubs[held], "edge-1", fakeKubelet(t, p, "edge-1"))
			eventually(t, holderIs(a, "edge-1", held))
			s := api.exec(t, "edge-1", false)
			s.say(t, "before\n")

			took := drain(hubs[stops], 3*time.Second)
			eventually(t, func() bool { return idle[0]() && idle[1]() })
			s.say(t, "after\n")
			s.end(t)
			if d := <-took; d >= 3*time.Second {
				t.Errorf("drained for %s after the last stream", d)
			}
		})
	}
}

func TestDrainEndsStreamsInTime(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	api := startEgress(t, p, a, edgeNode("edge-1"))
	get := startProxy(t, p, a, edgeNode("edge-2"))
	joinEdge(t, p, a, "edge-1", fakeKubelet(t, p, "edge-1"))
	joinEdge(t, p, a, "edge-2", fakeKubelet(t, p, "edge-2"))
	if _, err := get(metricsUser, "https://edge-2:10250/metrics/resource"); err != nil { // stays open, idle
		t.Fatal(err)
	}
	lines := api.logs(t, "edge-1")
	took := drain(a, time.Second)
	eventually(t, func() bool { return !a.HasTunnel("edge-2") })
	readLines(t, lines, 10)
	if d := <-took; d < 900*time.Millisecond || d > 8*time.Second {
		t.Errorf("drain with an endless stream took %s", d)
	}
	for lines.Scan() {
	}
}
