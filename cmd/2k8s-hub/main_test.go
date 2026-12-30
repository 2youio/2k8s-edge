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
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	authnv1 "k8s.io/api/authentication/v1"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	certutil "k8s.io/client-go/util/cert"
	"k8s.io/utils/ptr"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/apitest"
	"github.com/2youio/2k8s-edge/internal/apitest/policy"
	"github.com/2youio/2k8s-edge/internal/castore"
	"github.com/2youio/2k8s-edge/internal/clustercheck"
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
	redirectPort       string
	args               []string
}

const hubUser = "system:serviceaccount:2k8s-edge:2k8s-hub"

func newCore(t *testing.T) *core {
	t.Helper()
	c := &core{t: t, api: apitest.New(), hubCA: tunneltest.NewCA(t, "hub-ca"), clusterCA: tunneltest.NewCA(t, "cluster-ca"),
		tunnelAddr: tunneltest.FreeAddr(t), health: tunneltest.FreeAddr(t)}
	_, c.redirectPort, _ = net.SplitHostPort(tunneltest.FreeAddr(t))
	c.api.Users["t"] = authnv1.UserInfo{Username: hubUser}
	// All policies of the repository, as a cluster may have them. None may refuse what the hub does here.
	admit := policy.All(t, "../../deploy")
	c.api.Admit = func(w apitest.Write) error {
		err := admit(w)
		if err != nil {
			t.Errorf("%s: %v", w.Request, err)
		}
		return err
	}
	srv := httptest.NewTLSServer(c.api) // client-go sends a kubeconfig's token over TLS only
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	at := srv.Listener.Addr().(*net.TCPAddr)
	c.api.Put(&discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "kubernetes"},
		Endpoints: []discoveryv1.Endpoint{{Addresses: []string{at.IP.String()}}},
		Ports:     []discoveryv1.EndpointPort{{Name: ptr.To("https"), Port: ptr.To(int32(at.Port))}}})
	c.api.Put(caSecret(t, castore.HubCA, c.hubCA.Cert, c.hubCA.Key))
	c.args = []string{
		"-name", "core-a", "-kubeconfig", kubeconfig(t, dir, srv.URL),
		"-listen", c.tunnelAddr, "-health-listen", c.health, "-peer-listen", "127.0.0.1:0",
		"-tunnel-names", "localhost, 127.0.0.1", "-redirect-port", c.redirectPort,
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
	grants := apitest.LoadGrants(t, "../../deploy/hub/rbac.yaml", sa)
	i := slices.Index(c.args, "-client-ca")
	c.args = append(slices.Delete(c.args, i, i+2), "-kube-api-ca-namespaces", "kube-system")
	c.api.Put(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "extension-apiserver-authentication"},
		Data: map[string]string{"client-ca-file": string(c.clusterCA.PEM)}})
	t.Setenv("POD_NAME", "2k8s-hub-x")
	c.api.Put(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "2k8s-edge", Name: "2k8s-hub-x"}})
	app := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "app", OwnerReferences: []metav1.OwnerReference{
		{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "app", UID: "u", Controller: ptr.To(true)}}}, Spec: corev1.PodSpec{NodeName: "edge-1", Containers: []corev1.Container{{Name: "app", Image: "app:1"}}}}
	var conflict sync.Once
	c.api.Authorize = func(r apitest.Request) bool {
		if r.Verb == "patch" && r.Resource == "pods" && r.Name == "app" {
			conflict.Do(func() { c.api.Put(app) }) // to make the hub read it again
		}
		ok := grants.Allow(r)
		if !ok && (r.Verb != "delete" || r.Resource != "namespaces") { // the hub asks whether it may
			t.Errorf("not granted: %s", r)
		}
		return ok
	}
	conditions := func() map[corev1.PodConditionType]string {
		var pod corev1.Pod
		c.api.Get(apitest.Pods, "2k8s-edge", "2k8s-hub-x", &pod)
		reasons := map[corev1.PodConditionType]string{}
		for _, c := range pod.Status.Conditions {
			reasons[c.Type] = c.Reason
		}
		return reasons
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
	n.Labels[edgev1.LabelSite] = "berlin"
	c.api.Put(&edgev1.Site{ObjectMeta: metav1.ObjectMeta{Name: "berlin"}})
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	c.api.Put(n)
	c.api.Put(&edgev1.Site{ObjectMeta: metav1.ObjectMeta{Name: "paris"}, Spec: edgev1.SiteSpec{PodCIDR: "10.65.0.0/24"}})
	c.api.Put(app)
	c.api.Put(&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "moved"}})
	c.api.Put(&discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "moved-x", Labels: map[string]string{
		discoveryv1.LabelServiceName: "moved", discoveryv1.LabelManagedBy: "endpointslice-controller.k8s.io"}},
		Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.1"}, NodeName: ptr.To("edge-1"), Zone: ptr.To("old")}}})
	stop := c.start()
	c.tunnel("edge-1", "")
	c.tunnel("", token)
	tunneltest.Eventually(t, func() bool {
		return nodes.Condition(c.node("edge-1"), hub.ConditionEdgeConnected) != nil
	})
	want := map[corev1.PodConditionType]string{clustercheck.KubeletAccess: "NoRedirect", clustercheck.PodAccess: "TurnedOff", clustercheck.NodeCertificates: "NoneAsked", clustercheck.PodCertificates: "NoCA", clustercheck.Authorization: "OK"}
	tunneltest.Eventually(t, func() bool { return maps.Equal(conditions(), want) })
	if _, body := c.get("/metrics"); !strings.Contains(body, `edge_hub_cluster_check{check="edge.2you.io/KubeletAccess"} 0`) {
		t.Error("the check is not in the metrics")
	}
	old := edgeNode("edge-2") // gets no podCIDR, which makes an event
	old.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	c.api.Put(old)
	tunneltest.Eventually(t, func() bool {
		return slices.ContainsFunc(c.api.Requests(), func(r apitest.Request) bool { return r.Group == "events.k8s.io" })
	})
	answered := func(csr *certv1.CertificateSigningRequest) {
		c.api.Put(csr)
		tunneltest.Eventually(t, func() bool {
			return c.api.Get(apitest.CSRs, "", csr.Name, csr) && len(csr.Status.Conditions) == 1 && csr.Status.Conditions[0].Type == certv1.CertificateApproved
		})
	}
	c.api.Put(&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "kubernetes"}, Spec: corev1.ServiceSpec{ClusterIPs: []string{"10.96.0.1"}}})
	kubeAPI := request(t, "a", edgev1.SignerKubeAPIServing, &pkix.Name{CommonName: edgev1.KubeAPINamePrefix + "edge-1"}, nil, []net.IP{pki.Loopback})
	answered(kubeAPI)
	tunneltest.Eventually(t, func() bool { return c.api.Get(apitest.CSRs, "", "a", kubeAPI) && len(kubeAPI.Status.Certificate) > 0 })
	answered(request(t, "b", certv1.KubeletServingSignerName, &pkix.Name{CommonName: "system:node:edge-1", Organization: []string{"system:nodes"}}, []string{"edge-1"}, nil))
	answered(request(t, "c", certv1.KubeletServingSignerName, &pkix.Name{CommonName: "system:node:edge-1", Organization: []string{"system:nodes"}},
		edgev1.APIServiceNames, []net.IP{net.ParseIP("10.96.0.1"), net.ParseIP(edgev1.PodAPIAddress)}))
	tunneltest.EventuallyWithin(t, 30*time.Second, func() bool {
		var s corev1.Service
		return c.api.Get(corev1.SchemeGroupVersion.WithResource("services"), "default", "moved", &s) && s.Annotations[edgev1.AnnotationZonesRefreshed] != ""
	})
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

// TestRBACWithKubeEdge has KubeEdge nodes, allowed no more than deploy/kubeedge/rbac.yaml grants beside
// the hub's own rights.
func TestRBACWithKubeEdge(t *testing.T) {
	c := newCore(t)
	c.api.Serve(apitest.KubeEdge, true)
	sa := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: "2k8s-edge", Name: "2k8s-hub"}
	own := apitest.LoadGrants(t, "../../deploy/hub/rbac.yaml", sa)
	grants := apitest.LoadGrants(t, "../../deploy/kubeedge/rbac.yaml", sa)
	c.api.Authorize = func(r apitest.Request) bool {
		ok := grants.Allow(r) || own.Allow(r)
		if !ok {
			t.Errorf("not granted: %s", r)
		}
		return ok
	}
	kubeEdge := func(name string) {
		c.api.Put(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{edgev1.LabelEdgeRole: "", edgev1.LabelSite: "berlin"}},
			Spec: corev1.NodeSpec{PodCIDR: "10.244.1.0/24"},
			Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{Architecture: "arm64", KubeletVersion: "v1.33.0-kubeedge-v1.20.0"},
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}})
	}
	kubeEdge("edge-1")
	c.start()
	did := func(verb string) func() bool {
		return func() bool {
			return slices.ContainsFunc(c.api.Requests(), func(r apitest.Request) bool { return r.Verb == verb && r.Resource == "nodegroups" })
		}
	}
	tunneltest.Eventually(t, did("create"))
	kubeEdge("edge-2") // joins the group of the first
	tunneltest.Eventually(t, did("patch"))
	if unused := grants.Unused(); len(unused) > 0 {
		t.Errorf("granted and not used:\n%s", strings.Join(unused, "\n"))
	}
}

// TestRBACWithCalico has the hub make, take over, put back and delete IPPools, allowed no more than
// deploy/calico/rbac.yaml grants beside the hub's own rights, and by the policies.
func TestRBACWithCalico(t *testing.T) {
	c := newCore(t)
	c.args = append(c.args, "-pod-cidrs", "none")
	sa := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: "2k8s-edge", Name: "2k8s-hub"}
	own := apitest.LoadGrants(t, "../../deploy/hub/rbac.yaml", sa)
	grants := apitest.LoadGrants(t, "../../deploy/calico/rbac.yaml", sa)
	c.api.Authorize = func(r apitest.Request) bool {
		ok := grants.Allow(r) || own.Allow(r)
		if !ok {
			t.Errorf("not granted: %s", r)
		}
		return ok
	}
	pools := schema.GroupVersionResource{Group: "crd.projectcalico.org", Version: "v1", Resource: "ippools"}
	sites := edgev1.SchemeGroupVersion.WithResource("sites")
	hand := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "crd.projectcalico.org/v1", "kind": "IPPool", "metadata": map[string]any{"name": "by-hand"},
		"spec": map[string]any{"cidr": "10.65.0.0/20", "blockSize": int64(26), "nodeSelector": "topology.2you.io/site == 'paris'", "vxlanMode": "Always"}}}
	c.api.Put(hand)
	c.api.Put(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "2k8s-edge", Name: edgev1.SiteSettingsName},
		Data: map[string]string{edgev1.SiteSettingsKey: "{pools: calico, podCIDR: 10.64.0.0/10, ipPool: {vxlanMode: Always}}"}})
	c.api.Put(&edgev1.Site{ObjectMeta: metav1.ObjectMeta{Name: "berlin"}})
	c.api.Put(&edgev1.Site{ObjectMeta: metav1.ObjectMeta{Name: "paris"}, Spec: edgev1.SiteSpec{PodCIDR: "10.65.0.0/20"}})
	n := edgeNode("edge-1")
	n.Labels[edgev1.LabelSite] = "berlin"
	n.Spec.Taints = []corev1.Taint{{Key: edgev1.TaintPodCIDRPending, Effect: corev1.TaintEffectNoSchedule}}
	c.api.Put(n)
	c.start()
	pool := func(name string) map[string]any {
		u := map[string]any{}
		c.api.Get(pools, "", name, &u)
		return u
	}
	tunneltest.Eventually(t, func() bool {
		n := c.node("edge-1")
		return pool("berlin")["spec"] != nil && len(n.Spec.Taints) == 0 && n.Labels[corev1.LabelTopologyZone] == "berlin"
	})
	if cidr, _, _ := unstructured.NestedString(pool("berlin"), "spec", "cidr"); cidr != "10.64.0.0/20" {
		t.Errorf("range %s", cidr)
	}
	tunneltest.Eventually(t, func() bool {
		label, _, _ := unstructured.NestedString(pool("by-hand"), "metadata", "labels", edgev1.LabelPoolSite)
		return label == "paris"
	})

	// The label of the node goes, and then the Site with its pool.
	apitest.Edit(c.api, apitest.Nodes, "", "edge-1", func(n *corev1.Node) { delete(n.Labels, edgev1.LabelSite) })
	apitest.Edit(c.api, sites, "", "berlin", func(s *edgev1.Site) { s.DeletionTimestamp = new(metav1.Now()) })
	tunneltest.EventuallyWithin(t, 40*time.Second, func() bool {
		return !c.api.Get(sites, "", "berlin", &edgev1.Site{}) && len(pool("berlin")) == 0
	})
	if len(pool("by-hand")) == 0 {
		t.Error("another pool went, too")
	}
	if unused := grants.Unused(); len(unused) > 0 {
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

func TestRunBadFiles(t *testing.T) {
	dir := t.TempDir()
	kc := kubeconfig(t, dir, "http://127.0.0.1:1")
	if err := run(context.Background(), []string{"-name", "a", "-apiserver", "x:1", "-kubeconfig", kc}); err == nil || !strings.Contains(err.Error(), "tunnel-names") {
		t.Fatalf("no tunnel names: %v", err)
	}
	for _, bad := range []string{"wss://hub.example", "hub.example:443", "hub,[::1]"} {
		if err := run(context.Background(), []string{"-name", "a", "-apiserver", "x:1", "-tunnel-names", bad, "-kubeconfig", kc}); err == nil || !strings.Contains(err.Error(), "neither a DNS name") {
			t.Errorf("-tunnel-names %s: %v", bad, err)
		}
	}
	if err := run(context.Background(), []string{"-name", "a", "-apiserver", "x:1", "-tunnel-names", "hub", "-kubeconfig", dir + "/missing"}); err == nil {
		t.Fatal("missing kubeconfig accepted")
	}
	if err := run(context.Background(), []string{"-name", "a", "-apiserver", "x:1", "-tunnel-names", "hub", "-kubeconfig", kc, "-client-ca", dir + "/missing"}); err == nil {
		t.Fatal("missing CA accepted")
	}
	if err := run(context.Background(), []string{"-name", "a", "-apiserver", "x:1", "-leader-elect-lease-duration", "0"}); err == nil || !strings.Contains(err.Error(), "lease") {
		t.Fatalf("a Lease of no time: %v", err)
	}
	if err := run(context.Background(), []string{"-name", "a", "-apiserver", "x:1", "-kubelet-proxy-listen", ":0"}); err == nil || !strings.Contains(err.Error(), "kubelet-proxy-user") {
		t.Fatalf("a kubelet proxy for everyone: %v", err)
	}
	if err := run(context.Background(), []string{"-default-pod-cidr", "10.0.0.0/30"}); err == nil {
		t.Fatal("a range without room accepted")
	}
	if err := run(context.Background(), []string{"-name", "a", "-pod-cidrs", "node"}); err == nil || !strings.Contains(err.Error(), "neither hub nor none") {
		t.Fatalf("podCIDRs from nobody: %v", err)
	}
	if err := run(context.Background(), []string{"-name", "a", "-pod-cidrs", "none", "-default-pod-cidr", "10.200.0.0/16"}); err == nil ||
		!strings.Contains(err.Error(), "--pod-cidrs=none") || !strings.Contains(err.Error(), "--default-pod-cidr") {
		t.Fatalf("no podCIDRs, and a range for them: %v", err)
	}
}
