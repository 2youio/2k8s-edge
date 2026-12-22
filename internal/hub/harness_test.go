package hub

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	authnv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

// pki is shared by a test's hubs: the hub CA signs serving certs, the cluster CA node certs.
type pki struct {
	hubCA, clusterCA *tunneltest.CA
}

func newPKI(t *testing.T) *pki {
	return &pki{hubCA: tunneltest.NewCA(t, "2k8s-hub-ca"), clusterCA: tunneltest.NewCA(t, "kubernetes-ca")}
}

func (p *pki) nodeCert(t *testing.T, node string) tls.Certificate {
	return p.clusterCA.Issue(t, tunneltest.NodeLeaf(node)).TLS
}

// echoServer is a TCP server echoing every connection: a stand-in apiserver.
func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); c.Close() }()
		}
	}()
	return ln.Addr().String()
}

type testHub struct {
	*Hub
	srv      *httptest.Server
	peerAddr string
	metrics  *prometheus.Registry
}

type hubOpts struct {
	apiserver string
	client    *fake.Clientset
	cond      *ConditionWriter
}

// bootstrapReviews makes the fake apiserver accept token "good" as a bootstrap token,
// "sa" as a ServiceAccount, and reject the rest.
func bootstrapReviews(c *fake.Clientset) {
	c.PrependReactor("create", "tokenreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		tr := a.(k8stesting.CreateAction).GetObject().(*authnv1.TokenReview).DeepCopy()
		switch tr.Spec.Token {
		case "good":
			tr.Status = authnv1.TokenReviewStatus{Authenticated: true, User: authnv1.UserInfo{
				Username: "system:bootstrap:abcdef", Groups: []string{bootstrappersGroup, "system:authenticated"}}}
		case "sa":
			tr.Status = authnv1.TokenReviewStatus{Authenticated: true, User: authnv1.UserInfo{
				Username: "system:serviceaccount:default:x", Groups: []string{"system:serviceaccounts"}}}
		default:
			tr.Status = authnv1.TokenReviewStatus{Error: "invalid"}
		}
		return true, tr, nil
	})
}

func startHub(t *testing.T, p *pki, name string, o hubOpts) *testHub {
	t.Helper()
	if o.client == nil {
		o.client = fake.NewClientset()
		bootstrapReviews(o.client)
	}
	if o.apiserver == "" {
		o.apiserver = echoServer(t)
	}
	th := &testHub{metrics: prometheus.NewRegistry()}
	var d net.Dialer
	h := New(Config{
		Name:          name,
		Auth:          &Authenticator{Client: o.client},
		DialAPIServer: func(ctx context.Context) (net.Conn, error) { return d.DialContext(ctx, "tcp", o.apiserver) },
		DialPeer:      func(ctx context.Context, addr string) (net.Conn, error) { return d.DialContext(ctx, "tcp", addr) },
		Conditions:    o.cond,
		Registerer:    th.metrics,
		Logger:        quiet,
	})
	th.Hub = h
	dir := t.TempDir()
	cert, key := p.hubCA.Issue(t, tunneltest.Localhost(name)).Write(t, dir, "tls")
	tlsCfg, err := TunnelTLS(cert, key, tunneltest.Write(t, dir, "ca.crt", p.clusterCA.PEM))
	if err != nil {
		t.Fatal(err)
	}
	th.srv = httptest.NewUnstartedServer(h)
	th.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	th.srv.Listener = tls.NewListener(th.srv.Listener, tlsCfg)
	th.srv.Start()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	th.peerAddr = ln.Addr().String()
	go func() { _ = h.ServePeers(ln) }()
	t.Cleanup(func() { h.Close(); th.srv.Close() })
	return th
}

func (th *testHub) url() string { return "wss://" + th.srv.Listener.Addr().String() + tunnel.Path }

func (th *testHub) peer() Peer { return Peer{Name: th.cfg.Name, Addr: th.peerAddr} }

// dialEdge opens a raw tunnel (no reconnects) with cert or token.
func dialEdge(t *testing.T, p *pki, th *testHub, cert *tls.Certificate, token string) (*yamux.Session, error) {
	t.Helper()
	conn, err := tunnel.DialWebSocket(context.Background(), tunnel.DialOptions{URL: th.url(), TLSConfig: tlsClient(p, cert)}, token)
	if err != nil {
		return nil, err
	}
	s := tunnel.ClientSession(conn)
	t.Cleanup(func() { s.Close() })
	return s, nil
}

// nodeEdge connects node to th and serves kubelet streams with an echo.
func nodeEdge(t *testing.T, p *pki, th *testHub, node string) *yamux.Session {
	t.Helper()
	c := p.nodeCert(t, node)
	s, err := dialEdge(t, p, th, &c, "")
	if err != nil {
		t.Fatal(err)
	}
	go serveKubeletEcho(s)
	eventually(t, func() bool { return th.role(node) == roleHolder })
	return s
}

func serveKubeletEcho(s *yamux.Session) {
	_ = tunnel.Serve(s, func(h tunnel.Header, st net.Conn) {
		defer st.Close()
		if h.Target != tunnel.TargetKubelet {
			tunnel.Refuse(st, "no")
			return
		}
		if tunnel.Admit(st) == nil {
			_, _ = io.Copy(st, st)
		}
	})
}

func roundTrip(t *testing.T, c net.Conn, msg string) {
	t.Helper()
	if _, err := c.Write([]byte(msg)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(msg))
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != msg {
		t.Fatalf("round trip %q: got %q, %v", msg, buf, err)
	}
}

var eventually = tunneltest.Eventually

func metric(c prometheus.Collector) float64 { return testutil.ToFloat64(c) }

func tlsClient(p *pki, cert *tls.Certificate) *tls.Config {
	cfg := &tls.Config{RootCAs: p.hubCA.Pool()}
	if cert != nil { // sent even when the hub's CA list does not name its issuer
		cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return cert, nil }
	}
	return cfg
}

var quiet = slog.New(slog.DiscardHandler)

// gauge reads one of h's label-less gauges by name.
func (th *testHub) gauge(t *testing.T, name string) float64 {
	t.Helper()
	mfs, err := th.metrics.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() == name {
			return mf.GetMetric()[0].GetGauge().GetValue()
		}
	}
	t.Fatalf("no metric %s", name)
	return 0
}

func (th *testHub) peerCount(t *testing.T) float64 { return th.gauge(t, "edge_hub_peers") }

// nodeUp returns the hub's node-up series as "node=value" words.
func (th *testHub) nodeUp(t *testing.T) string {
	t.Helper()
	mfs, err := th.metrics.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, mf := range mfs {
		if mf.GetName() == "edge_hub_node_tunnel_up" {
			for _, m := range mf.GetMetric() {
				out = append(out, fmt.Sprintf("%s=%v", m.GetLabel()[0].GetValue(), m.GetGauge().GetValue()))
			}
		}
	}
	return strings.Join(out, " ")
}

// peerSession returns h's connection to its peer, nil while it has none.
func peerSession(h *testHub, peer string) *yamux.Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	if pc := h.peers[peer]; pc != nil {
		return pc.sess
	}
	return nil
}
