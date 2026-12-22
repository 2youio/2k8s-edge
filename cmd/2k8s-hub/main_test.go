package main

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	appsv1 "k8s.io/api/apps/v1"
	authnv1 "k8s.io/api/authentication/v1"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	certutil "k8s.io/client-go/util/cert"
	"k8s.io/utils/ptr"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/apitest"
	"github.com/2youio/2k8s-edge/internal/castore"
	"github.com/2youio/2k8s-edge/internal/controller/leader"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/hub"
	"github.com/2youio/2k8s-edge/internal/pki"
	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

func kubeconfig(t *testing.T, dir, server string) string {
	return tunneltest.Write(t, dir, "kubeconfig", fmt.Appendf(nil, `apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "%s", insecure-skip-tls-verify: true}}]
contexts: [{name: c, context: {cluster: c, user: u}}]
users: [{name: u, user: {token: t}}]
current-context: c
`, server))
}

func TestRunRequiresName(t *testing.T) {
	t.Setenv("NODE_NAME", "")
	if err := run(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "name") {
		t.Fatalf("got %v", err)
	}
	if err := run(context.Background(), []string{"-bogus"}); err == nil {
		t.Fatal("unknown flag accepted")
	}
}

// core is the files and addresses of a hub, and the apiserver it uses.
type core struct {
	t                  *testing.T
	api                *apitest.Server
	hubCA, clusterCA   *tunneltest.CA
	tunnelAddr, health string
	args               []string
}

const hubUser = "system:serviceaccount:2k8s-edge:2k8s-hub"

func newCore(t *testing.T) *core {
	t.Helper()
	c := &core{t: t, api: apitest.New(), hubCA: tunneltest.NewCA(t, "hub-ca"), clusterCA: tunneltest.NewCA(t, "cluster-ca"),
		tunnelAddr: tunneltest.FreeAddr(t), health: tunneltest.FreeAddr(t)}
	c.api.Users["t"] = authnv1.UserInfo{Username: hubUser}
	srv := httptest.NewTLSServer(c.api) // client-go sends a kubeconfig's token over TLS only
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	c.api.Put(caSecret(t, castore.HubCA, c.hubCA.Cert, c.hubCA.Key))
	c.args = []string{
		"-name", "core-a", "-apiserver", srv.Listener.Addr().String(), "-kubeconfig", kubeconfig(t, dir, srv.URL),
		"-listen", c.tunnelAddr, "-health-listen", c.health, "-peer-listen", "127.0.0.1:0",
		"-tunnel-names", "localhost, 127.0.0.1",
		"-client-ca", tunneltest.Write(t, dir, "cluster.crt", c.clusterCA.PEM),
		"-drain", "100ms", "-debounce", "50ms", "-controllers-delay", "0", "-leader-elect-lease-duration", "1500ms",
	}
	return c
}

// caSecret is the Secret of a CA of the hubs.
func caSecret(t *testing.T, name string, cert *x509.Certificate, key crypto.Signer) *corev1.Secret {
	t.Helper()
	certPEM, keyPEM, err := (&pki.CA{Cert: cert, Key: key}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "2k8s-edge", Name: name}, Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{corev1.TLSCertKey: certPEM, corev1.TLSPrivateKeyKey: keyPEM}}
}

// start runs the hub until the test or the returned func ends it.
func (c *core) start() (stop func()) {
	stop = tunneltest.Run(c.t, func(ctx context.Context) error { return run(ctx, c.args) })
	tunneltest.Eventually(c.t, func() bool { return c.ready() })
	return stop
}

func (c *core) get(path string) (int, string) {
	resp, err := http.Get("http://" + c.health + path)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (c *core) ready() bool { code, _ := c.get("/readyz"); return code == http.StatusOK }

// tunnel opens a tunnel as a node, or with a bootstrap token if that is not empty.
func (c *core) tunnel(node, token string) *yamux.Session {
	c.t.Helper()
	cfg := &tls.Config{RootCAs: c.hubCA.Pool()}
	if token == "" {
		cfg.Certificates = []tls.Certificate{c.clusterCA.Issue(c.t, tunneltest.NodeLeaf(node)).TLS}
	}
	conn, err := tunnel.DialWebSocket(c.t.Context(), tunnel.DialOptions{URL: "wss://" + c.tunnelAddr + tunnel.Path, TLSConfig: cfg}, token)
	if err != nil {
		c.t.Fatal(err)
	}
	s := tunnel.ClientSession(conn)
	c.t.Cleanup(func() { s.Close() })
	return s
}

func TestRunServesAndDrains(t *testing.T) {
	c := newCore(t)
	stop := c.start()
	if code, _ := c.get("/healthz"); code != http.StatusOK {
		t.Fatal("not healthy")
	}
	s := c.tunnel("edge-1", "")
	for _, metric := range []string{`edge_hub_node_tunnel_up{node="edge-1"} 1`, "go_goroutines", "controller_runtime_"} {
		tunneltest.Eventually(t, func() bool {
			_, body := c.get("/metrics")
			return strings.Contains(body, metric)
		})
	}

	conn, err := tls.Dial("tcp", c.tunnelAddr, &tls.Config{RootCAs: c.hubCA.Pool(), NextProtos: []string{"h2", "http/1.1"}})
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if proto := conn.ConnectionState().NegotiatedProtocol; proto != "http/1.1" {
		t.Fatalf("tunnel listener speaks %q", proto)
	}

	stop()
	if c.ready() {
		t.Fatal("ready after the stop")
	}
	<-s.CloseChan()
}

func edgeNode(name string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge}}}
}

func (c *core) node(name string) *corev1.Node {
	var n corev1.Node
	c.api.Get(apitest.Nodes, "", name, &n)
	return &n
}

// The controllers come and go, with the CRDs and the Lease; the tunnels stay.
func TestTunnelsOutliveTheControllers(t *testing.T) {
	c := newCore(t)
	c.args = append(c.args, "-default-pod-cidr", "10.64.0.0/16")
	c.api.Serve(edgev1.GroupName, false)
	c.api.Put(edgeNode("edge-1"))
	c.start()
	s := c.tunnel("edge-1", "")
	connected := func() bool {
		cond := nodes.Condition(c.node("edge-1"), hub.ConditionEdgeConnected)
		return cond != nil && cond.Status == corev1.ConditionTrue
	}
	tunneltest.Eventually(t, connected)

	c.api.Serve(edgev1.GroupName, true)
	tunneltest.Eventually(t, func() bool { return c.node("edge-1").Spec.PodCIDR != "" })

	c.api.TakeLease("2k8s-edge", leader.LeaseName)
	tunneltest.Eventually(t, func() bool { return c.api.LeaseHolder("2k8s-edge", leader.LeaseName) != "other" })
	c.api.Put(edgeNode("edge-2"))
	tunneltest.Eventually(t, func() bool { return c.node("edge-2").Spec.PodCIDR != "" })
	if s.IsClosed() || !connected() {
		t.Fatal("the tunnel went with the controllers")
	}
}

// TestRBAC takes the hub through all it does, allowed no more than deploy/hub/rbac.yaml grants.
func TestRBAC(t *testing.T) {
	c := newCore(t)
	sa := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: "2k8s-edge", Name: "2k8s-hub"}
	grants := apitest.LoadGrants(t, "../../deploy/hub/rbac.yaml", sa, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "2k8s-hub-ca-publisher"}, Subjects: []rbacv1.Subject{sa},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "2k8s-hub-ca-publisher"}})
	c.args = append(c.args, "-kube-api-ca-namespaces", "kube-system")
	app := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "app", OwnerReferences: []metav1.OwnerReference{
		{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "app", UID: "u", Controller: ptr.To(true)}}}, Spec: corev1.PodSpec{NodeName: "edge-1"}}
	var conflict sync.Once
	c.api.Authorize = func(r apitest.Request) bool {
		if r.Verb == "patch" && r.Resource == "pods" {
			conflict.Do(func() { c.api.Put(app) }) // to make the hub read it again
		}
		ok := grants.Allow(r)
		if !ok {
			t.Errorf("not granted: %s", r)
		}
		return ok
	}
	const token = "abcdef.0123456789abcdef"
	c.api.Users[token] = authnv1.UserInfo{Username: "system:bootstrap:abcdef", Groups: []string{edgev1.BootstrapGroup}}

	// CAs about to expire, and ConfigMaps that are out of date.
	for name, ca := range map[string]*tunneltest.CA{castore.HubCA: c.hubCA, castore.KubeAPICA: tunneltest.NewCA(t, castore.KubeAPICA)} {
		expiring := *ca.Cert
		expiring.NotAfter = time.Now().Add(time.Minute)
		der, err := x509.CreateCertificate(rand.Reader, &expiring, &expiring, ca.Key.Public(), ca.Key)
		if err != nil {
			t.Fatal(err)
		}
		cert, _ := x509.ParseCertificate(der)
		c.api.Put(caSecret(t, name, cert, ca.Key))
	}
	for _, cm := range []metav1.ObjectMeta{{Namespace: "2k8s-edge", Name: castore.HubCA}, {Namespace: "2k8s-edge", Name: castore.KubeAPICA}, {Namespace: "kube-system", Name: castore.KubeAPICA}} {
		c.api.Put(&corev1.ConfigMap{ObjectMeta: cm})
	}

	n := edgeNode("edge-1")
	n.Labels[edgev1.LabelSite] = "berlin" // the hub makes the Site
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	c.api.Put(n)
	c.api.Put(&edgev1.Site{ObjectMeta: metav1.ObjectMeta{Name: "paris"}, Spec: edgev1.SiteSpec{PodCIDR: "10.65.0.0/24"}})
	c.api.Put(app)
	stop := c.start()
	c.tunnel("edge-1", "")
	c.tunnel("", token)
	tunneltest.Eventually(t, func() bool {
		return nodes.Condition(c.node("edge-1"), hub.ConditionEdgeConnected) != nil
	})
	c.api.Put(&edgev1.EdgeNodeUpgrade{ObjectMeta: metav1.ObjectMeta{Name: "u"}, Spec: edgev1.EdgeNodeUpgradeSpec{
		Build: "b", Versions: edgev1.Versions{Kubelet: "v1.34.0", KubeAPI: "0.9.0"}}})
	tunneltest.Eventually(t, func() bool { // at the second poll
		return slices.ContainsFunc(c.api.Requests(), func(r apitest.Request) bool { return r.Subresource == "eviction" })
	})
	c.api.Put(edgeNode("edge-2")) // gets no podCIDR, which makes an event
	tunneltest.Eventually(t, func() bool {
		return slices.ContainsFunc(c.api.Requests(), func(r apitest.Request) bool { return r.Group == "events.k8s.io" })
	})
	answered := func(csr *certv1.CertificateSigningRequest) {
		c.api.Put(csr)
		tunneltest.Eventually(t, func() bool {
			return c.api.Get(apitest.CSRs, "", csr.Name, csr) && len(csr.Status.Conditions) == 1 && csr.Status.Conditions[0].Type == certv1.CertificateApproved
		})
	}
	kubeAPI := request(t, "a", edgev1.SignerKubeAPIServing, &pkix.Name{CommonName: edgev1.KubeAPINamePrefix + "edge-1"}, nil, []net.IP{pki.Loopback})
	answered(kubeAPI)
	tunneltest.Eventually(t, func() bool { return c.api.Get(apitest.CSRs, "", "a", kubeAPI) && len(kubeAPI.Status.Certificate) > 0 })
	answered(request(t, "b", certv1.KubeletServingSignerName, &pkix.Name{CommonName: "system:node:edge-1", Organization: []string{"system:nodes"}}, []string{"edge-1"}, nil))
	c.api.Delete(apitest.Nodes, "", "edge-1")
	tunneltest.Eventually(t, func() bool { return !c.api.Get(apitest.CSRs, "", "a", &certv1.CertificateSigningRequest{}) })
	stop()
	// The next hub makes what is gone.
	c.api.Delete(apitest.Secrets, "2k8s-edge", castore.KubeAPICA)
	for _, ns := range []string{"2k8s-edge", "kube-system"} {
		c.api.Delete(apitest.ConfigMaps, ns, castore.KubeAPICA)
	}
	stop = c.start()
	tunneltest.Eventually(t, func() bool {
		return c.api.Get(apitest.ConfigMaps, "kube-system", castore.KubeAPICA, &corev1.ConfigMap{})
	})
	stop()
	// The same event again is a patch; the first repeat comes after podCIDRRetry, a minute.
	unused := slices.DeleteFunc(grants.Unused(), func(s string) bool { return s == "patch events.events.k8s.io in default" })
	if len(unused) > 0 {
		t.Errorf("granted and not used:\n%s", strings.Join(unused, "\n"))
	}
}

// request is a certificate request of node edge-1.
func request(t *testing.T, name, signer string, subject *pkix.Name, dns []string, ips []net.IP) *certv1.CertificateSigningRequest {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	req, err := certutil.MakeCSR(key, subject, dns, ips)
	if err != nil {
		t.Fatal(err)
	}
	return &certv1.CertificateSigningRequest{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: certv1.CertificateSigningRequestSpec{
		SignerName: signer, Request: req, Username: "system:node:edge-1", Groups: []string{"system:nodes"},
		Usages: []certv1.KeyUsage{certv1.UsageDigitalSignature, certv1.UsageServerAuth}}}
}

func TestDaemonSet(t *testing.T) {
	var ds *appsv1.DaemonSet
	var svc *corev1.Service
	for _, o := range apitest.Decode(t, "../../deploy/hub/daemonset.yaml") {
		switch o := o.(type) {
		case *appsv1.DaemonSet:
			ds = o
		case *corev1.Service:
			svc = o
		}
	}
	pod, hubC := ds.Spec.Template.Spec, ds.Spec.Template.Spec.Containers[0]
	if !pod.HostNetwork || *pod.TerminationGracePeriodSeconds < 65 {
		t.Errorf("host network %v, grace %d s for a 60 s drain", pod.HostNetwork, *pod.TerminationGracePeriodSeconds)
	}
	if i := slices.IndexFunc(hubC.Env, func(e corev1.EnvVar) bool { return e.Name == "GOMEMLIMIT" }); i < 0 ||
		hubC.Env[i].Value != "900MiB" || hubC.Resources.Limits.Memory().String() != "1Gi" {
		t.Errorf("GOMEMLIMIT must stay below the memory limit: %+v, %+v", hubC.Env, hubC.Resources.Limits)
	}
	if svc.Name != "2k8s-hub-peers" || svc.Spec.ClusterIP != corev1.ClusterIPNone || svc.Namespace != ds.Namespace ||
		!labels.SelectorFromSet(svc.Spec.Selector).Matches(labels.Set(ds.Spec.Template.Labels)) {
		t.Errorf("peer Service %+v", svc)
	}
	// It stays off the edge nodes, those too that the hub has not labelled yet.
	var not []string
	for _, e := range pod.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions {
		if e.Operator == corev1.NodeSelectorOpDoesNotExist {
			not = append(not, e.Key)
		}
	}
	if want := []string{edgev1.LabelEdgeRole, edgev1.LabelEdgeAgent}; !slices.Equal(not, want) {
		t.Errorf("not on nodes with %v, want %v", not, want)
	}
	// Every file the default flags and the args name is under a mount.
	mounts := map[string]bool{}
	for _, m := range hubC.VolumeMounts {
		mounts[m.MountPath] = true
	}
	args := map[string]string{}
	for _, a := range hubC.Args {
		name, value, _ := strings.Cut(a, "=")
		args[name] = value
	}
	socket := args["--egress-socket"]
	for _, f := range []string{args["--client-ca"], socket} {
		if !mounts[path.Dir(f)] {
			t.Errorf("%s is not mounted: %v", f, mounts)
		}
	}
	// The apiserver opens the socket at its path on the host.
	i := slices.IndexFunc(pod.Volumes, func(v corev1.Volume) bool { return v.HostPath != nil })
	b, err := os.ReadFile("../../deploy/hub/egress-selector.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if want := "udsName: " + path.Join(pod.Volumes[i].HostPath.Path, path.Base(socket)) + "\n"; !strings.Contains(string(b), want) {
		t.Errorf("egress-selector.yaml has no %q", want)
	}
}

func TestRunBadFiles(t *testing.T) {
	dir := t.TempDir()
	kc := kubeconfig(t, dir, "http://127.0.0.1:1")
	if err := run(context.Background(), []string{"-name", "a", "-kubeconfig", kc}); err == nil || !strings.Contains(err.Error(), "tunnel-names") {
		t.Fatalf("no tunnel names: %v", err)
	}
	for _, bad := range []string{"wss://hub.example", "hub.example:443", "hub,[::1]"} {
		if err := run(context.Background(), []string{"-name", "a", "-tunnel-names", bad, "-kubeconfig", kc}); err == nil || !strings.Contains(err.Error(), "neither a DNS name") {
			t.Errorf("-tunnel-names %s: %v", bad, err)
		}
	}
	if err := run(context.Background(), []string{"-name", "a", "-tunnel-names", "hub", "-kubeconfig", dir + "/missing"}); err == nil {
		t.Fatal("missing kubeconfig accepted")
	}
	if err := run(context.Background(), []string{"-name", "a", "-tunnel-names", "hub", "-kubeconfig", kc, "-client-ca", dir + "/missing"}); err == nil {
		t.Fatal("missing CA accepted")
	}
	if err := run(context.Background(), []string{"-name", "a", "-leader-elect-lease-duration", "0"}); err == nil || !strings.Contains(err.Error(), "lease") {
		t.Fatalf("a Lease of no time: %v", err)
	}
	if err := run(context.Background(), []string{"-name", "a", "-kubelet-proxy-listen", ":0"}); err == nil || !strings.Contains(err.Error(), "kubelet-proxy-user") {
		t.Fatalf("a kubelet proxy for everyone: %v", err)
	}
	if err := run(context.Background(), []string{"-default-pod-cidr", "10.0.0.0/30"}); err == nil {
		t.Fatal("a range without room accepted")
	}
}
