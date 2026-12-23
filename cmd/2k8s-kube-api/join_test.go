package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	certutil "k8s.io/client-go/util/cert"
	csrutil "k8s.io/client-go/util/certificate/csr"
	"k8s.io/client-go/util/keyutil"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/agent"
	"github.com/2youio/2k8s-edge/internal/apitest"
	"github.com/2youio/2k8s-edge/internal/castore"
	"github.com/2youio/2k8s-edge/internal/controller/leader"
	"github.com/2youio/2k8s-edge/internal/hub"
	"github.com/2youio/2k8s-edge/internal/hub/hubtest"
	"github.com/2youio/2k8s-edge/internal/hubtls"
	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

// arg returns the value of a flag that 2k8s-kube-api was started with.
func (e *edge) arg(flag string) string { return e.args[slices.Index(e.args, flag)+1] }

// checkArgs are the arguments of a check: serve's that say how to reach the hub, which come first.
func (e *edge) checkArgs() []string {
	return append([]string{checkCommand}, e.args[:slices.Index(e.args, "-listen")]...)
}

func TestCheck(t *testing.T) {
	e := newEdge(t)
	flags := func(changes ...string) []string {
		args := e.checkArgs()
		args = append(args, "-timeout", "5s")
		return append(args, changes...)
	}
	fails := func(want string, args []string) {
		t.Helper()
		err := run(t.Context(), args)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %q", err, want)
		}
		if err != nil && strings.Contains(err.Error(), bootstrapToken) {
			t.Errorf("the token is in %q", err)
		}
	}
	if err := run(t.Context(), flags()); err != nil {
		t.Fatalf("with a token: %v", err)
	}
	fails("no certificate", flags("-wait-for-node", "-timeout", "300ms"))
	stale := tunneltest.Write(t, t.TempDir(), "token", []byte("abcdef.ffffffffffffffff"))
	fails("expired", flags("-bootstrap-token-file", stale))
	fails("no bootstrap token", flags("-bootstrap-token-file", ""))
	fails("cannot be reached", flags("-hub-url", "wss://"+tunneltest.FreeAddr(t)+"/", "-timeout", "300ms"))
	otherCA := tunneltest.Write(t, t.TempDir(), "ca", tunneltest.NewCA(t, "other").PEM)
	fails("certificate", flags("-hub-ca", otherCA, "-timeout", "300ms"))
	fails("hub-url", []string{checkCommand})
	fails("bogus", []string{checkCommand, "-bogus"})
	fails(`"newest"`, flags("-for-kubelet", "newest"))

	e.join()
	if err := run(t.Context(), flags("-bootstrap-token-file", stale)); err != nil {
		t.Fatalf("with the kubelet's certificate: %v", err)
	}
	wait := func(timeout string) []string {
		return flags("-wait-for-node", "-listen", e.arg("-listen"), "-pki-dir", e.arg("-pki-dir"), "-timeout", timeout)
	}
	fails("local-ca", wait("300ms"))
	e.api.Delete(apitest.Nodes, "", "edge-1")
	time.Sleep(1100 * time.Millisecond) // certificates have whole seconds
	e.join()
	e.start()
	fails("not found", wait("2s"))
	e.api.Put(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge-1"}})
	if err := run(t.Context(), wait("10s")); err != nil {
		t.Errorf("with a Node: %v", err)
	}
}

// TestSettings has the agent take what the cluster publishes, after a trial with a hub and an apiserver.
func TestSettings(t *testing.T) {
	e := newEdge(t)
	e.join()
	hubCA, _ := os.ReadFile(e.arg("-hub-ca"))
	next := tunneltest.NewCA(t, "next").PEM
	both := func(ca []byte) string { return string(ca) + string(next) }
	put := func(namespace, name string, data map[string]string) {
		e.api.Put(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Data: data})
	}
	// A test has one file for two CAs.
	clientCA := tunneltest.Write(t, e.dir, "client-ca.crt", e.clusterCA.PEM)
	e.args[slices.Index(e.args, "-client-ca")+1] = clientCA
	env := filepath.Join(e.agentDir(), "etc", "node.env")
	read := func(file string) string { b, _ := os.ReadFile(file); return string(b) }

	for name, c := range map[string]struct {
		namespace, name string
		data            map[string]string
		says            string
	}{
		"hub's CA": {agent.ConfigNamespace, castore.HubCA, map[string]string{castore.CertKey: string(next)}, "with the CA of the hubs: "},
		"address":  {agent.ConfigNamespace, edgev1.NodeSettingsName, map[string]string{"hub-url": "wss://" + tunneltest.FreeAddr(t) + "/tunnel"}, "no hub at"},
		"cluster":  {agent.ConfigNamespace, "kube-root-ca.crt", map[string]string{"ca.crt": string(next)}, "the apiserver with the CA"},
		"clients":  {"kube-system", "extension-apiserver-authentication", map[string]string{"client-ca-file": string(next)}, "the kubelet's certificate"},
		"path":     {agent.ConfigNamespace, edgev1.NodeSettingsName, map[string]string{"hub-url": strings.TrimSuffix(e.arg("-hub-url"), "/tunnel")}, "it answers 404 Not Found"},
	} {
		t.Run(name, func(t *testing.T) {
			put(c.namespace, c.name, c.data)
			stop := e.start()
			tunneltest.Eventually(t, func() bool { return strings.Contains(e.condition().Message, c.says) })
			stop()
			e.api.Delete(corev1.SchemeGroupVersion.WithResource("configmaps"), c.namespace, c.name)
			if read(e.arg("-hub-ca")) != string(hubCA) || !strings.Contains(read(env), "HUB_URL="+e.arg("-hub-url")+"\n") || read(clientCA) != string(e.clusterCA.PEM) || read(e.arg("-apiserver-ca")) != string(e.clusterCA.PEM) {
				t.Error("something was applied")
			}
		})
	}

	other := strings.Replace(e.arg("-hub-url"), "127.0.0.1", "[::ffff:127.0.0.1]", 1) // the same hub
	put(agent.ConfigNamespace, castore.HubCA, map[string]string{castore.CertKey: both(hubCA)})
	put(agent.ConfigNamespace, "kube-root-ca.crt", map[string]string{"ca.crt": both(e.clusterCA.PEM)})
	put("kube-system", "extension-apiserver-authentication", map[string]string{"client-ca-file": both(e.clusterCA.PEM)})
	put(agent.ConfigNamespace, edgev1.NodeSettingsName, map[string]string{"releases-url": "https://mirror.example", "hub-url": other})
	stop := e.start()
	tunneltest.Eventually(t, func() bool {
		return strings.Contains(read(e.systemctlLog()), "restart --no-block 2k8s-kube-api.service")
	})
	stop()
	if read(e.arg("-hub-ca")) != both(hubCA) || read(clientCA) != both(e.clusterCA.PEM) || read(e.arg("-apiserver-ca")) != both(e.clusterCA.PEM) ||
		!strings.Contains(read(env), "RELEASES_URL=https://mirror.example\n") {
		t.Errorf("not applied; node.env:\n%s", read(env))
	}
	if !strings.Contains(read(env), "HUB_URL="+other+"\n") {
		t.Errorf("another address of the hub was not applied; node.env:\n%s", read(env))
	}
	e.start()
	tunneltest.Eventually(t, func() bool {
		var n corev1.Node
		e.api.Get(apitest.Nodes, "", "edge-1", &n)
		return n.Annotations[edgev1.AnnotationSettings] != ""
	})
}

const (
	otherToken = "fedcba.0123456789abcdef" // a bootstrap token that is not for edge nodes
	hubToken   = "hub-token"
)

// joinCore runs what a cluster has for joins, each with only what the manifests grant it: a hub
// with its own CA, its controllers, and kube-controller-manager.
func (e *edge) joinCore() (*hub.Hub, kubernetes.Interface) {
	t := e.t
	hubSA := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: "2k8s-edge", Name: "2k8s-hub"}
	group := func(name string) rbacv1.Subject {
		return rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: rbacv1.GroupKind, Name: name}
	}
	grants := map[string][]*apitest.Grants{
		"hub":                 {apitest.LoadGrants(t, "../../deploy/hub/rbac.yaml", hubSA)},
		edgev1.BootstrapGroup: {apitest.LoadGrants(t, "../../deploy/node/bootstrap-rbac.yaml", group(edgev1.BootstrapGroup))},
		"system:nodes":        {apitest.LoadGrants(t, "../../deploy/node/bootstrap-rbac.yaml", group("system:nodes")), e.grants},
	}
	authorize := func(r apitest.Request) bool {
		if r.User == nodeUser && nodeMay(r) || r.User == saUser {
			return true
		}
		for _, g := range r.Groups {
			for _, granted := range grants[g] {
				if granted.Allow(r) {
					return true
				}
			}
		}
		return false
	}
	e.api.Change(func() {
		e.api.Authorize = authorize
		e.api.Users[hubToken] = authnv1.UserInfo{Username: "system:serviceaccount:2k8s-edge:2k8s-hub", Groups: []string{"hub"}}
		e.api.Users[bootstrapToken] = authnv1.UserInfo{Username: "system:bootstrap:abcdef", Groups: []string{"system:bootstrappers", edgev1.BootstrapGroup}}
		e.api.Users[otherToken] = authnv1.UserInfo{Username: "system:bootstrap:fedcba", Groups: []string{"system:bootstrappers"}}
	})
	e.api.Delete(apitest.Nodes, "", "edge-1")
	e.api.Put(&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "kubernetes"}, Spec: corev1.ServiceSpec{ClusterIPs: []string{"10.96.0.1"}}})
	tunneltest.Run(t, func(ctx context.Context) error { return e.api.ControllerManager(ctx, e.clusterCA) })

	rc := &rest.Config{Host: e.apiserver.URL, BearerToken: hubToken, TLSClientConfig: rest.TLSClientConfig{Insecure: true}}
	client, err := kubernetes.NewForConfig(rc)
	if err != nil {
		t.Fatal(err)
	}
	certs := &hubtls.Certs{Store: &castore.Store{Client: client, Namespace: "2k8s-edge", Name: castore.HubCA}, Names: []string{"127.0.0.1"}}
	log := slog.New(slog.DiscardHandler)
	tunneltest.Run(t, func(ctx context.Context) error { certs.Run(ctx, log); return nil })
	tunneltest.Eventually(t, certs.Ready)
	h, url, _ := hubtest.Serve(t, tunnel.ServerTLS(certs.Tunnel, e.clusterCA.Pool()), client, e.apiserver.Listener.Addr().String())
	setArg(t, e.args, "-hub-url", url)
	tunneltest.Run(t, func(ctx context.Context) error {
		leader.Run(ctx, leader.Config{REST: rc, Namespace: "2k8s-edge", Tunnels: h, APIServer: func(context.Context) (*x509.Certificate, error) { return e.apiserver.Certificate(), nil }, LeaseDuration: 1500 * time.Millisecond, Logger: log})
		return nil
	})
	// The installer copies the CA to the node.
	tunneltest.Write(t, e.dir, "hub-ca.crt", []byte(e.configMap(castore.HubCA)))
	return h, client
}

// configMap waits for a CA that the hub publishes.
func (e *edge) configMap(name string) string {
	e.t.Helper()
	var cm corev1.ConfigMap
	tunneltest.Eventually(e.t, func() bool {
		return e.api.Get(apitest.ConfigMaps, "2k8s-edge", name, &cm) && cm.Data[castore.CertKey] != ""
	})
	return cm.Data[castore.CertKey]
}

// request gets a certificate for node edge-1 as the kubelet does, and returns it with its key
// in PEM.
func (e *edge) request(cs kubernetes.Interface, signer string, usage certv1.KeyUsage, dns []string, ips []net.IP) ([]byte, error) {
	e.t.Helper()
	keyPEM, err := keyutil.MakeEllipticPrivateKeyPEM()
	if err != nil {
		e.t.Fatal(err)
	}
	key, err := keyutil.ParsePrivateKeyPEM(keyPEM)
	if err != nil {
		e.t.Fatal(err)
	}
	req, err := certutil.MakeCSR(key, &pkix.Name{CommonName: nodeUser, Organization: []string{"system:nodes"}}, dns, ips)
	if err != nil {
		e.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(e.t.Context(), 15*time.Second)
	defer cancel()
	name, uid, err := csrutil.RequestCertificateWithContext(ctx, cs, req, "", signer, nil, []certv1.KeyUsage{certv1.UsageDigitalSignature, usage}, key)
	if err != nil {
		return nil, err
	}
	cert, err := csrutil.WaitForCertificate(ctx, cs, name, uid)
	return append(cert, keyPEM...), err
}

func (e *edge) clientCert(cs kubernetes.Interface) tls.Certificate {
	e.t.Helper()
	b, err := e.request(cs, certv1.KubeAPIServerClientKubeletSignerName, certv1.UsageClientAuth, nil, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	c, err := tls.X509KeyPair(b, b)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(e.kubeletCert(), b, 0o600); err != nil {
		e.t.Fatal(err)
	}
	return c
}

// TestJoin takes a node from its bootstrap token to its certificates and its Node, and removes it.
func TestJoin(t *testing.T) {
	e := newEdge(t)
	h, core := e.joinCore()
	ctx := t.Context()

	checkArgs := e.checkArgs()
	if err := run(ctx, checkArgs); err != nil {
		t.Fatal(err)
	}
	stop := e.start()

	// The kubelet's client certificate, with the token, through the tunnel opened with it.
	if _, err := e.request(e.client(otherToken, nil), certv1.KubeAPIServerClientKubeletSignerName, certv1.UsageClientAuth, nil, nil); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("a token of another group: %v", err)
	}
	if h.HasTunnel("edge-1") {
		t.Fatal("a tunnel of the node before it has its certificate")
	}
	cert := e.clientCert(e.client(bootstrapToken, nil))
	// The tunnel looks for the certificate every 2 s.
	tunneltest.EventuallyWithin(t, 20*time.Second, func() bool { return h.HasTunnel("edge-1") })
	kubelet := e.client("", &cert)

	// The Node, and with it the kubelet's serving certificate.
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge-1", Labels: map[string]string{edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge}}}
	node, err := kubelet.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.0.2.10"}, {Type: corev1.NodeHostName, Address: "edge-1"}}
	e.api.Put(node)
	b, err := e.request(kubelet, certv1.KubeletServingSignerName, certv1.UsageServerAuth, []string{"edge-1"}, []net.IP{net.IPv4(192, 0, 2, 10)})
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(b)
	serving, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := serving.Verify(x509.VerifyOptions{Roots: e.clusterCA.Pool(), DNSName: "192.0.2.10"}); err != nil {
		t.Fatal(err)
	}
	tunneltest.Eventually(t, func() bool {
		var n corev1.Node
		e.api.Get(apitest.Nodes, "", "edge-1", &n)
		_, ok := n.Labels[edgev1.LabelEdgeRole]
		return ok
	})

	// The local listener gets a certificate that pods trust; the kubelet still trusts it too.
	pods, err := certutil.NewPoolFromBytes([]byte(e.configMap(castore.KubeAPICA)))
	if err != nil {
		t.Fatal(err)
	}
	tunneltest.Eventually(t, func() bool {
		_, err := e.clientWith(pods, saToken, nil).CoreV1().ConfigMaps("kube-system").List(ctx, metav1.ListOptions{})
		return err == nil
	})
	if _, err := e.client("", &cert).CoreV1().Nodes().Get(ctx, "edge-1", metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
	e.clientCert(e.client("", &cert)) // renewed with the one it has

	// Its certificate has expired while it was offline: a new token brings the same Node back.
	stop()
	tunneltest.Eventually(t, func() bool { return !h.HasTunnel("edge-1") })
	expired := e.clusterCA.Issue(t, tunneltest.Leaf{CN: nodeUser, Orgs: []string{edgev1.NodesGroup}, NotAfter: time.Now().Add(-time.Hour)})
	if err := os.WriteFile(e.kubeletCert(), append(expired.CertPEM, expired.KeyPEM...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, checkArgs); err != nil {
		t.Fatalf("an expired certificate and a token: %v", err)
	}
	e.start()
	cert = e.clientCert(e.client(bootstrapToken, nil))
	tunneltest.EventuallyWithin(t, 20*time.Second, func() bool { return h.HasTunnel("edge-1") })
	if _, err := e.client("", &cert).CoreV1().Nodes().Get(ctx, "edge-1", metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}

	e.api.Delete(apitest.Nodes, "", "edge-1")
	tunneltest.Eventually(t, func() bool { return !h.HasTunnel("edge-1") })
	if err := run(ctx, checkArgs); err == nil || !strings.Contains(err.Error(), "reset this host") {
		t.Errorf("a removed node with its old certificate and a token: %v", err)
	}
	tunneltest.Eventually(t, func() bool {
		list, err := core.CertificatesV1().CertificateSigningRequests().List(ctx, metav1.ListOptions{})
		return err == nil && len(list.Items) == 0
	})
}

// TestHostFilesUseKnownFlags parses the flags that the units and join.sh pass.
func TestHostFilesUseKnownFlags(t *testing.T) {
	flags := regexp.MustCompile(` --([a-z-]+)(=?)`)
	for file, args := range map[string][]string{
		"2k8s-kube-api.service":        nil,
		"2k8s-kube-api-failed.service": {agent.RollbackCommand},
		"join.sh":                      {checkCommand},
	} {
		b, err := os.ReadFile("../../deploy/node/" + file)
		if err != nil {
			t.Fatal(err)
		}
		found := flags.FindAllStringSubmatch(string(b), -1)
		if len(found) == 0 {
			t.Errorf("%s: no flags", file)
		}
		for _, m := range found {
			switch {
			case m[2] != "":
				args = append(args, "-"+m[1]+"=1s") // for a duration too
			case strings.HasPrefix(m[1], "wait-"): // the others are other programs'
				args = append(args, "-"+m[1])
			}
		}
		if err := run(t.Context(), append(args, "-bogus")); err == nil || !strings.Contains(err.Error(), "bogus") {
			t.Errorf("%s: %v", file, err)
		}
	}
}

// TestHostFilesUseTheDefaults checks that join.sh puts what the flags' defaults name there.
func TestHostFilesUseTheDefaults(t *testing.T) {
	b, err := os.ReadFile("../../deploy/node/join.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := strings.NewReplacer("$ROOT", "", "$etc", "/etc/2k8s-kube-api", "$state", "/var/lib/2k8s-kube-api", "$kubelet_dir", "/var/lib/kubelet").Replace(string(b))
	for _, w := range []string{"=/opt/2k8s-edge\n", "=" + kubeletCert + "\n", defaultHubCA, defaultClientCA, defaultAPIServerCA, defaultPKIDir, defaultListen} {
		if !strings.Contains(script, w) {
			t.Errorf("join.sh has no %q", w)
		}
	}
}
