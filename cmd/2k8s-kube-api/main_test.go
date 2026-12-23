package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	certutil "k8s.io/client-go/util/cert"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/agent"
	"github.com/2youio/2k8s-edge/internal/apitest"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/hub/hubtest"
	"github.com/2youio/2k8s-edge/internal/kubeapi/satoken/satokentest"
	"github.com/2youio/2k8s-edge/internal/kubeapi/serving"
	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

const (
	saToken        = "sa-token"
	saUser         = "system:serviceaccount:kube-system:kube-proxy-edge"
	bootstrapToken = "abcdef.0123456789abcdef"
	nodeUser       = "system:node:edge-1"
)

// edge is a node's files, and the core it talks to: an apiserver behind a hub.
type edge struct {
	t         *testing.T
	api       *apitest.Server
	apiserver *httptest.Server
	grants    *apitest.Grants
	clusterCA *tunneltest.CA
	issuer    *satokentest.Issuer
	podToken  string // the answer to a TokenRequest
	dir       string
	addr      string // the local listener's
	podAddr   string // the pods' listener's
	args      []string
	stopHub   func()
}

func newEdge(t *testing.T) *edge {
	t.Helper()
	e := &edge{t: t, api: apitest.New(), clusterCA: tunneltest.NewCA(t, "cluster-ca"), dir: t.TempDir()}
	e.api.Users[saToken] = authnv1.UserInfo{Username: saUser}
	e.api.Users[bootstrapToken] = authnv1.UserInfo{Username: "system:bootstrap:abcdef", Groups: []string{edgev1.BootstrapGroup}}
	e.grants = apitest.LoadGrants(t, "../../deploy/node/rbac.yaml",
		rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: rbacv1.GroupKind, Name: "system:nodes"})
	e.api.Authorize = func(r apitest.Request) bool {
		return r.User != nodeUser || nodeMay(r) || e.grants.Allow(r)
	}
	e.api.Put(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge-1"}})
	e.issuer = satokentest.New(t)
	apiserver := httptest.NewUnstartedServer(e.tokens(e.api))
	apiserver.TLS = &tls.Config{ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: e.clusterCA.Pool(),
		Certificates: []tls.Certificate{e.clusterCA.Issue(t, tunneltest.Leaf{CN: "apiserver", DNS: []string{"kubernetes.default.svc"}}).TLS}}
	apiserver.EnableHTTP2 = true
	apiserver.StartTLS()
	t.Cleanup(apiserver.Close)
	e.apiserver = apiserver

	hubCA := tunneltest.NewCA(t, "hub-ca")
	clusterCAFile := tunneltest.Write(t, e.dir, "cluster-ca.crt", e.clusterCA.PEM)
	e.api.Users["hub"] = authnv1.UserInfo{Username: "hub"}
	hubClient, err := kubernetes.NewForConfig(&rest.Config{Host: apiserver.URL, BearerToken: "hub", TLSClientConfig: rest.TLSClientConfig{Insecure: true}})
	if err != nil {
		t.Fatal(err)
	}
	hubURL, stopHub := hubtest.Start(t, hubCA, e.clusterCA, hubClient, apiserver.Listener.Addr().String())
	e.stopHub, e.addr, e.podAddr = stopHub, tunneltest.FreeAddr(t), tunneltest.FreeAddr(t)
	e.args = []string{
		"-hub-url", hubURL,
		"-hub-ca", tunneltest.Write(t, e.dir, "hub-ca.crt", hubCA.PEM),
		"-cert", e.kubeletCert(), "-key", e.kubeletCert(),
		"-bootstrap-token-file", tunneltest.Write(t, e.dir, "token", []byte(bootstrapToken+"\n")),
		"-listen", e.addr, "-pod-listen", e.podAddr, "-pki-dir", e.pkiDir(),
		"-client-ca", clusterCAFile, "-apiserver-ca", clusterCAFile,
		"-store", filepath.Join(e.dir, "cache.db"), "-agent-dir", e.agentDir(),
	}
	e.installSystemctl()
	releases := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(releases.Close)
	e.args = append(e.args, "-releases-url", releases.URL)
	return e
}

func (e *edge) kubeletCert() string { return filepath.Join(e.dir, "kubelet-client-current.pem") }
func (e *edge) pkiDir() string      { return filepath.Join(e.dir, "pki") }
func (e *edge) agentDir() string    { return filepath.Join(e.dir, "agent") }

// nodeMay is what the node authorizer lets node edge-1 do.
func nodeMay(r apitest.Request) bool {
	return r.Resource == "nodes" && (r.Name == "edge-1" && r.Verb != "delete" || r.Verb == "create") ||
		r.Resource == "certificatesigningrequests" && r.Subresource == "" && slices.Contains([]string{"create", "get", "list", "watch"}, r.Verb)
}

// join gives the node the kubelet's certificate, which it returns.
func (e *edge) join() tls.Certificate {
	c := e.clusterCA.Issue(e.t, tunneltest.NodeLeaf("edge-1"))
	c.WriteBoth(e.t, e.dir, filepath.Base(e.kubeletCert()))
	return c.TLS
}

// installSystemctl lays out the agent's directory, and puts a systemctl first in PATH that
// only notes its arguments.
func (e *edge) installSystemctl() {
	e.t.Helper()
	bin := filepath.Join(e.agentDir(), "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		e.t.Fatal(err)
	}
	etc := filepath.Join(e.agentDir(), "etc")
	if err := os.MkdirAll(etc, 0o755); err != nil {
		e.t.Fatal(err)
	}
	tunneltest.Write(e.t, etc, "node.env", []byte("NODE_NAME=edge-1\nHUB_URL="+e.arg("-hub-url")+"\n"))
	for _, f := range []string{"kubelet-v1.33.0", "2k8s-kube-api-0.8.0", "2k8s-kube-api-0.9.0"} {
		tunneltest.Write(e.t, bin, f, nil)
	}
	for link, to := range map[string]string{"kubelet": "kubelet-v1.33.0", "2k8s-kube-api": "2k8s-kube-api-0.9.0"} {
		if err := os.Symlink(to, filepath.Join(bin, link)); err != nil {
			e.t.Fatal(err)
		}
	}
	path := filepath.Join(e.dir, "path")
	if err := os.Mkdir(path, 0o755); err != nil {
		e.t.Fatal(err)
	}
	script := "#!/bin/sh\necho \"$*\" >>" + e.systemctlLog() + "\n"
	for _, name := range []string{"systemctl", "systemd-run"} {
		if err := os.WriteFile(filepath.Join(path, name), []byte(script), 0o755); err != nil {
			e.t.Fatal(err)
		}
	}
	e.t.Setenv("PATH", path+":"+os.Getenv("PATH"))
}

func (e *edge) systemctlLog() string { return filepath.Join(e.dir, "systemctl.log") }

// start runs 2k8s-kube-api until the test or the returned func ends it.
func (e *edge) start() (stop func()) {
	e.t.Helper()
	stop = tunneltest.Run(e.t, func(ctx context.Context) error { return run(ctx, e.args) })
	tunneltest.Eventually(e.t, func() bool { return listens(e.addr) })
	return stop
}

func listens(addr string) bool {
	c, err := net.Dial("tcp", addr)
	if err == nil {
		c.Close()
	}
	return err == nil
}

// client returns a client of the local listener with a token or a certificate.
func (e *edge) client(token string, cert *tls.Certificate) *kubernetes.Clientset {
	e.t.Helper()
	return e.clientWith(e.localCA(), token, cert)
}

func (e *edge) localCA() *x509.CertPool {
	e.t.Helper()
	p, err := certutil.NewPool(filepath.Join(e.pkiDir(), serving.LocalCAFile))
	if err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *edge) clientWith(roots *x509.CertPool, token string, cert *tls.Certificate) *kubernetes.Clientset {
	e.t.Helper()
	cfg := &tls.Config{RootCAs: roots}
	if cert != nil {
		cfg.Certificates = []tls.Certificate{*cert}
	}
	tr := &http.Transport{TLSClientConfig: cfg, ForceAttemptHTTP2: true}
	e.t.Cleanup(tr.CloseIdleConnections)
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: "https://" + e.addr, BearerToken: token, Transport: tr})
	if err != nil {
		e.t.Fatal(err)
	}
	return cs
}

// upstream returns the apiserver's requests for a resource, as "verb user token".
func (e *edge) upstream(resource string) []string {
	var out []string
	for _, r := range e.api.Requests() {
		if r.Resource == resource {
			out = append(out, strings.TrimSpace(r.Verb+" "+r.User+" "+r.Token))
		}
	}
	return out
}

func count(list []string, s string) (n int) {
	for _, v := range list {
		if v == s {
			n++
		}
	}
	return n
}

func (e *edge) condition() corev1.NodeCondition {
	var n corev1.Node
	e.api.Get(apitest.Nodes, "", "edge-1", &n)
	if c := nodes.Condition(&n, edgev1.ConditionEdgeSoftwareCurrent); c != nil {
		return *c
	}
	return corev1.NodeCondition{}
}

func TestReadsGoThroughTheCache(t *testing.T) {
	e := newEdge(t)
	kubeletCert := e.join()
	e.api.Put(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "a"}, Data: map[string]string{"k": "1"}})
	stop := e.start()
	ctx := t.Context()

	cms := e.client(saToken, nil).CoreV1().ConfigMaps("kube-system")
	if cm, err := cms.Get(ctx, "a", metav1.GetOptions{}); err != nil || cm.Data["k"] != "1" {
		t.Fatalf("get: %v %v", cm, err)
	}
	list, err := cms.List(ctx, metav1.ListOptions{})
	if err != nil || len(list.Items) != 1 {
		t.Fatalf("list: %v %v", list, err)
	}
	e.api.Put(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "b"}})
	for range 2 {
		w, err := cms.Watch(ctx, metav1.ListOptions{ResourceVersion: list.ResourceVersion})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Stop()
		if ev := <-w.ResultChan(); ev.Object == nil || ev.Object.(*corev1.ConfigMap).Name != "b" {
			t.Fatalf("event %+v", ev)
		}
	}
	got := e.upstream("configmaps")
	for _, verb := range []string{"get", "list", "watch"} {
		if count(got, verb+" "+saUser+" "+saToken) == 0 {
			t.Errorf("no %s with the ServiceAccount's token upstream: %q", verb, got)
		}
	}
	if n := count(got, "watch "+saUser+" "+saToken); n != 1 {
		t.Errorf("%d upstream watches for two local ones", n)
	}

	if _, err := e.client("", &kubeletCert).CoreV1().Nodes().Get(ctx, "edge-1", metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := e.upstream("nodes"); count(got, "get "+nodeUser) == 0 {
		t.Errorf("the kubelet's read did not go upstream as the node: %q", got)
	}
	if _, err := e.client("", nil).CoreV1().Nodes().Get(ctx, "edge-1", metav1.GetOptions{}); !apierrors.IsUnauthorized(err) {
		t.Errorf("no credentials: %v", err)
	}

	began := time.Now()
	stop() // with the watches open
	if d := time.Since(began); d > requestGrace {
		t.Errorf("open watches held up the stop for %s", d)
	}
	e.start()
	if _, err := cms.Get(ctx, "a", metav1.GetOptions{}); err != nil {
		t.Fatalf("after a restart on the same store: %v", err)
	}
}

func TestSiteLocalEndpoints(t *testing.T) {
	e := newEdge(t)
	node := func(site string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge-1", Labels: map[string]string{edgev1.LabelSite: site}}}
	}
	e.api.Put(node("a"))
	e.api.Put(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge-2"}})
	slice := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "web"}, AddressType: discoveryv1.AddressTypeIPv4}
	for _, at := range [][2]string{{"edge-1", ""}, {"edge-2", "a"}, {"edge-3", "b"}} {
		ep := discoveryv1.Endpoint{Addresses: []string{at[0]}, NodeName: &at[0]}
		if at[1] != "" {
			ep.Zone = &at[1]
		}
		slice.Endpoints = append(slice.Endpoints, ep)
	}
	e.api.Put(slice)
	stop := e.start()
	client := e.client(saToken, nil).DiscoveryV1().EndpointSlices("")
	addresses := func(s *discoveryv1.EndpointSlice) string {
		var out []string
		for _, ep := range s.Endpoints {
			out = append(out, ep.Addresses...)
		}
		return strings.Join(out, " ")
	}
	shown := func() string {
		l, err := client.List(t.Context(), metav1.ListOptions{})
		if err != nil {
			return err.Error()
		}
		return addresses(&l.Items[0])
	}

	if got := shown(); got != "" {
		t.Fatalf("shown before the node is known: %q", got)
	}
	e.join()
	tunneltest.Eventually(t, func() bool { return shown() == "edge-1 edge-2" })
	list, err := client.List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	w, err := client.Watch(t.Context(), metav1.ListOptions{ResourceVersion: list.ResourceVersion})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	e.api.Put(node("b"))
	for got := ""; got != "edge-1 edge-3"; {
		ev := <-w.ResultChan()
		if ev.Type != watch.Modified {
			t.Fatalf("after the node moved: %+v", ev)
		}
		// What was listed may come again: that it is of site a cannot be told by its resourceVersion.
		if got = addresses(ev.Object.(*discoveryv1.EndpointSlice)); got != "edge-1 edge-3" && got != "edge-1 edge-2" {
			t.Fatalf("after the node moved: %q", got)
		}
	}
	if got := shown(); got != "edge-1 edge-3" {
		t.Fatalf("a list older than an event: %q", got)
	}
	for _, r := range e.api.Requests() {
		if r.User == nodeUser && r.Resource == "nodes" && r.Name != "edge-1" {
			t.Errorf("reads other Nodes: %s", r)
		}
	}

	// Offline after a restart it still knows the site, from the first answer on.
	stop()
	e.stopHub()
	e.start()
	if got := shown(); got != "edge-1 edge-3" {
		t.Fatalf("offline after a restart: %q", got)
	}
}

func TestAnswersOfflineAtOnce(t *testing.T) {
	e := newEdge(t)
	e.start()
	cms := e.client(saToken, nil).CoreV1().ConfigMaps("kube-system")
	if _, err := cms.List(t.Context(), metav1.ListOptions{}); err != nil {
		t.Fatal(err)
	}
	e.stopHub()
	time.Sleep(offlineAfter + time.Second)
	began := time.Now()
	if _, err := cms.List(t.Context(), metav1.ListOptions{}); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(began); d > 2*time.Second {
		t.Fatalf("a stored list took %s", d)
	}
}

func TestStartsBeforeTheKubeletHasACertificate(t *testing.T) {
	e := newEdge(t)
	early := e.clusterCA.Issue(t, tunneltest.NodeLeaf("edge-1")).TLS
	e.start()
	ctx := t.Context()
	// The kubelet's bootstrap goes through, with its token.
	if _, err := e.client(bootstrapToken, nil).CoreV1().ConfigMaps("kube-system").List(ctx, metav1.ListOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client("", &early).CoreV1().Nodes().Get(ctx, "edge-1", metav1.GetOptions{}); !apierrors.IsUnauthorized(err) {
		t.Fatalf("a client certificate before the kubelet's own is there: %v", err)
	}
	kubeletCert := e.join()
	if _, err := e.client("", &kubeletCert).CoreV1().Nodes().Get(ctx, "edge-1", metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
	tunneltest.Eventually(t, func() bool { return e.condition().Reason == edgev1.ReasonCurrent })
}

func TestCoreReachesTheKubelet(t *testing.T) {
	e := newEdge(t)
	e.join()
	// A hub that opens a stream to the kubelet on the first tunnel, and to something else.
	hubCA, results := tunneltest.NewCA(t, "hub-ca"), make(chan string, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := tunnel.Upgrade(w, r)
		if err != nil {
			return
		}
		s := tunnel.ServerSession(conn)
		defer s.Close()
		if _, err := tunnel.Open(r.Context(), s, tunnel.Header{Target: "ssh"}); err == nil {
			t.Error("another target reached")
		}
		b := make([]byte, 5)
		c, err := tunnel.Open(r.Context(), s, tunnel.Header{Target: tunnel.TargetKubelet})
		if err == nil {
			_, _ = io.WriteString(c, "hello")
			_, err = io.ReadFull(c, b)
		}
		select {
		case results <- fmt.Sprintf("%s %v", b, err):
		default:
		}
		<-s.CloseChan()
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{hubCA.Issue(t, tunneltest.Localhost("hub")).TLS}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	setArg(t, e.args, "-hub-url", "wss://"+srv.Listener.Addr().String()+tunnel.Path)
	setArg(t, e.args, "-hub-ca", tunneltest.Write(t, e.dir, "other-hub-ca.crt", hubCA.PEM))
	config := agent.KubeletConfigFile(e.agentDir())
	if err := os.MkdirAll(filepath.Dir(config), 0o755); err != nil {
		t.Fatal(err)
	}
	tunneltest.Write(t, filepath.Dir(config), filepath.Base(config), fmt.Appendf(nil, "port: %d\n", netip.MustParseAddrPort(tunneltest.EchoServer(t)).Port()))
	e.start()
	select {
	case got := <-results:
		if got != "hello <nil>" {
			t.Fatal(got)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("no stream reached the kubelet")
	}
}

func TestAgent(t *testing.T) {
	e := newEdge(t)
	e.join()
	e.start()
	tunneltest.Eventually(t, func() bool { return e.condition().Reason == edgev1.ReasonCurrent })

	// The watch wakes the agent, which finds the build's sums but does not trust the releases' server.
	sum := strings.Repeat("0", 64)
	e.api.Put(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: agent.ConfigNamespace, Name: agent.ArtifactsName},
		Data: map[string]string{"b": sum + "  kubelet-v1.34.0-linux-" + runtime.GOARCH + "\n"}})
	e.api.Put(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge-1", Annotations: map[string]string{
		edgev1.AnnotationTargetVersion: nodes.Encode(edgev1.Target{Build: "b", Versions: edgev1.Versions{Kubelet: "v1.34.0", KubeAPI: version}})}}})
	tunneltest.Eventually(t, func() bool {
		c := e.condition()
		return c.Reason == edgev1.ReasonFetchFailed && strings.Contains(c.Message, "/kubelet-v1.34.0/kubelet-v1.34.0-linux-"+runtime.GOARCH+": tls: failed to verify certificate")
	})

	e.api.Put(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: agent.ConfigNamespace, Name: agent.ConfigName},
		Data: map[string]string{agent.ConfigKey: "kind: KubeletConfiguration\n"}})
	tunneltest.Eventually(t, func() bool {
		b, _ := os.ReadFile(e.systemctlLog())
		return strings.Contains(string(b), "restart kubelet.service")
	})
	if unused := e.grants.Unused(); len(unused) > 0 {
		t.Errorf("deploy/node/rbac.yaml grants what the agent does not use: %q", unused)
	}
}

func TestRollback(t *testing.T) {
	e := newEdge(t)
	args := []string{agent.RollbackCommand, "-" + agent.DirFlag, e.agentDir()}
	if err := run(t.Context(), args); err != nil {
		t.Fatalf("with no switch to undo: %v", err)
	}
	if _, err := os.Stat(e.systemctlLog()); err == nil {
		t.Fatal("restarted something with no switch to undo")
	}
	tunneltest.Write(t, e.agentDir(), "agent-state.json", []byte(
		`{"attempt":{"target":{"build":"b","kubelet":"v1.33.0","kubeApi":"0.9.0"},"kubelet":"v1.33.0"},`+
			`"pending":{"component":"2k8s-kube-api","previous":"0.8.0"}}`))
	if err := run(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	if to, _ := os.Readlink(filepath.Join(e.agentDir(), "bin", "2k8s-kube-api")); to != "2k8s-kube-api-0.8.0" {
		t.Fatalf("linked to %s", to)
	}
	if b, _ := os.ReadFile(e.systemctlLog()); !strings.Contains(string(b), "restart --no-block 2k8s-kube-api.service") {
		t.Fatalf("systemctl %s", b)
	}
	if err := run(t.Context(), []string{agent.RollbackCommand, "-bogus"}); err == nil {
		t.Fatal("unknown flag accepted")
	}
}

func TestHealthChecks(t *testing.T) {
	e := newEdge(t)
	e.join()
	stop := e.start()
	kubelet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer kubelet.Close()
	h := healthChecks(kubelet.URL, e.addr, tunnel.KeyPairLoader(e.kubeletCert(), e.kubeletCert()))
	tunneltest.Eventually(t, func() bool { return h.Healthy(t.Context(), agent.KubeAPI) == nil })
	if err := h.Healthy(t.Context(), agent.Kubelet); err != nil {
		t.Fatal(err)
	}
	// Offline the cache answers /version, but an upgrade needs a way to the apiserver.
	kubeletCert, err := tunnel.KeyPairLoader(e.kubeletCert(), e.kubeletCert())()
	if err != nil {
		t.Fatal(err)
	}
	dc := e.client("", kubeletCert).Discovery()
	if _, err := dc.ServerVersion(); err != nil {
		t.Fatal(err)
	}
	e.stopHub()
	time.Sleep(offlineAfter + time.Second)
	if _, err := dc.ServerVersion(); err != nil {
		t.Errorf("/version offline: %v", err)
	}
	if h.Healthy(t.Context(), agent.KubeAPI) == nil {
		t.Error("healthy without a tunnel")
	}
	stop()
	if h.Healthy(t.Context(), agent.KubeAPI) == nil {
		t.Fatal("healthy when stopped")
	}
}

func TestDiscoveryAndHealthOffline(t *testing.T) {
	e := newEdge(t)
	stop := e.start()
	dc := e.client(saToken, nil).Discovery()
	_, want, err := dc.ServerGroupsAndResources()
	if err != nil || len(want) == 0 {
		t.Fatalf("%v %v", want, err)
	}
	get := func(path string) string { // with no credentials
		t.Helper()
		c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: e.localCA()}, DisableKeepAlives: true}}
		resp, err := c.Get("https://" + e.addr + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.Status + " " + string(b)
	}
	if got := get("/readyz?verbose"); !strings.Contains(got, "[+]cache ok\n[+]tunnel ok\n") {
		t.Errorf("online: %s", got)
	}
	e.stopHub()
	stop()
	e.start()
	time.Sleep(offlineAfter + time.Second)
	if _, got, err := dc.ServerGroupsAndResources(); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("after a restart offline: %v %v", got, err)
	}
	for _, p := range []string{"/healthz", "/livez", "/readyz"} {
		if got := get(p); got != "200 OK ok" {
			t.Errorf("%s offline: %s", p, got)
		}
	}
	if got := get("/readyz?verbose"); !strings.HasPrefix(got, "200 OK") || !strings.Contains(got, "[-]tunnel down for ") {
		t.Errorf("offline: %s", got)
	}
}

func TestRunRefusesBadFlags(t *testing.T) {
	e := newEdge(t)
	if err := run(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "hub-url") {
		t.Errorf("no hub: %v", err)
	}
	if err := run(t.Context(), []string{"-bogus"}); err == nil {
		t.Error("unknown flag accepted")
	}
	if err := run(t.Context(), append(slices.Clone(e.args), "-releases-url", "http://mirror")); err == nil || !strings.Contains(err.Error(), "releases-url") {
		t.Errorf("a mirror without TLS: %v", err)
	}
	for _, addr := range []string{"0.0.0.0:10550", "10.0.0.1:10550", "[fe80::1]:10550", "169.254.20.11", "169.254.20.11:0"} {
		args := slices.Clone(e.args)
		setArg(t, args, "-pod-listen", addr)
		if err := run(t.Context(), args); err == nil || !strings.Contains(err.Error(), "the pods' API address") {
			t.Errorf("-pod-listen %s: %v", addr, err)
		}
	}
	for _, f := range []string{"-hub-ca", "-client-ca", "-apiserver-ca", "-store"} {
		args := slices.Clone(e.args)
		setArg(t, args, f, filepath.Join(e.dir, "none", "none"))
		if err := run(t.Context(), args); err == nil {
			t.Errorf("%s to a missing file accepted", f)
		}
	}
	args := slices.Clone(e.args)
	setArg(t, args, "-pki-dir", e.kubeletCert()+"/none")
	e.join()
	if err := run(t.Context(), args); err == nil {
		t.Error("-pki-dir below a file accepted")
	}
	ln, err := net.Listen("tcp", e.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := run(t.Context(), e.args); err == nil {
		t.Error("listened on a taken address")
	}
}

// setArg changes the value of a flag that args has.
func setArg(t *testing.T, args []string, flag, value string) {
	t.Helper()
	i := slices.Index(args, flag)
	if i < 0 {
		t.Fatalf("no %s in %q", flag, args)
	}
	args[i+1] = value
}

// proxyHub puts a hub in the place of the edge's that serves its streams, and gives the sessions.
func (e *edge) proxyHub(sessions chan<- *yamux.Session) (stop func()) {
	e.t.Helper()
	hubCA := tunneltest.NewCA(e.t, "hub-ca")
	apiserver := e.apiserver.Listener.Addr().String()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := tunnel.Upgrade(w, r)
		if err != nil {
			return
		}
		s := tunnel.ServerSession(conn)
		defer s.Close()
		select {
		case sessions <- s:
		default:
		}
		_ = tunnel.Serve(s, tunnel.ToLocal(func() (string, error) { return apiserver, nil }))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{hubCA.Issue(e.t, tunneltest.Localhost("hub")).TLS}}
	srv.StartTLS()
	setArg(e.t, e.args, "-hub-url", "wss://"+srv.Listener.Addr().String()+tunnel.Path)
	setArg(e.t, e.args, "-hub-ca", tunneltest.Write(e.t, e.dir, "proxy-hub-ca.crt", hubCA.PEM))
	return srv.Close
}

// The core reaches pods of this node, which it knows from the apiserver, and nothing else of it.
func TestCoreReachesPods(t *testing.T) {
	e := newEdge(t)
	e.join()
	e.api.Change(func() { e.api.Authorize = nil })
	e.api.Put(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "odd"}, Spec: corev1.PodSpec{NodeName: "edge-1"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIPs: []corev1.PodIP{{IP: "127.0.0.1"}}}})
	e.api.Put(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "elsewhere"}, Spec: corev1.PodSpec{NodeName: "edge-2"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIPs: []corev1.PodIP{{IP: "10.112.0.5"}}}})
	sessions := make(chan *yamux.Session, 1)
	e.t.Cleanup(e.proxyHub(sessions))
	e.start()
	s := <-sessions
	ask := func(addr string) string {
		_, err := tunnel.Open(t.Context(), s, tunnel.Header{Target: tunnel.TargetPod, Addr: addr})
		if err == nil {
			return "reached"
		}
		return err.Error()
	}
	// That the address is the host's is only looked at for one that a pod has.
	tunneltest.EventuallyWithin(t, 30*time.Second, func() bool { return strings.Contains(ask("127.0.0.1:22"), "127.0.0.1 is an address of the host") })
	for _, addr := range []string{"10.112.0.5:80", "192.0.2.1:22"} {
		if got := ask(addr); !strings.Contains(got, "no pod of this node has the address") {
			t.Errorf("%s: %s", addr, got)
		}
	}
}

// TestFlagsOfTheUnitBefore: an upgrade starts this version with the unit of the release before it, in
// testdata/units-before, and the way back starts that release with the unit of this one. After a release,
// the file is to be replaced by its deploy/node.
func TestFlagsOfTheUnitBefore(t *testing.T) {
	var known []string
	for _, file := range []string{"testdata/units-before/2k8s-kube-api.service", "../../deploy/node/2k8s-kube-api.service"} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		_, command, ok := strings.Cut(strings.ReplaceAll(string(b), "\\\n", " "), "\nExecStart=")
		if !ok {
			t.Fatalf("%s has no command", file)
		}
		command, _, _ = strings.Cut(command, "\n")
		args := strings.Fields(command)[1:]
		var names []string
		for _, arg := range args {
			name, _, _ := strings.Cut(arg, "=")
			if names = append(names, name); known != nil && !slices.Contains(known, name) {
				t.Errorf("the release before does not know %s", name)
			}
		}
		known = names
		args = append(args, "--releases-url=no-url") // it ends there, before it does anything
		if err := serve(t.Context(), args); err == nil || !strings.HasPrefix(err.Error(), "--releases-url: ") {
			t.Errorf("%s: %v", file, err)
		}
	}
}
