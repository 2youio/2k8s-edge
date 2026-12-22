package csr

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	certutil "k8s.io/client-go/util/cert"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/controllertest"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/pki"
)

func node(name, ip string, labels ...string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeHostName, Address: name}, {Type: corev1.NodeInternalIP, Address: ip}}}}
	for _, l := range labels {
		n.Labels[l] = ""
		if l == edgev1.LabelEdgeAgent {
			n.Labels[l] = edgev1.EdgeAgent2k8sEdge
		}
	}
	return n
}

// request is a certificate request; its zero values are filled in for node edge-1.
type request struct {
	signer, user, cn string
	groups, orgs     []string
	dns              []string
	ips              []string
	email            string
	uri              string
	more             func(*x509.CertificateRequest)
	usages           []certv1.KeyUsage
	age              time.Duration
	seconds          *int32
	approved         bool
}

func (q request) build(t *testing.T) *certv1.CertificateSigningRequest {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.CertificateRequest{Subject: pkix.Name{CommonName: q.cn, Organization: q.orgs}, DNSNames: q.dns}
	for _, ip := range q.ips {
		tmpl.IPAddresses = append(tmpl.IPAddresses, net.ParseIP(ip))
	}
	if q.email != "" {
		tmpl.EmailAddresses = []string{q.email}
	}
	if q.uri != "" {
		tmpl.URIs = []*url.URL{{Scheme: "spiffe", Host: q.uri}}
	}
	if q.more != nil {
		q.more(tmpl)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, tmpl, key)
	if err != nil {
		t.Fatal(err)
	}
	csr := &certv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "csr", CreationTimestamp: metav1.NewTime(time.Now().Add(-q.age))},
		Spec: certv1.CertificateSigningRequestSpec{SignerName: q.signer, Username: q.user, Groups: q.groups, Usages: q.usages,
			ExpirationSeconds: q.seconds, Request: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})},
	}
	if q.approved {
		setCondition(csr, certv1.CertificateApproved, "Manual", "")
	}
	return csr
}

func kubelet(change func(*request)) request {
	q := request{signer: certv1.KubeletServingSignerName, user: "system:node:edge-1", cn: "system:node:edge-1",
		groups: []string{"system:nodes", "system:authenticated"}, orgs: []string{"system:nodes"},
		dns: []string{"edge-1"}, ips: []string{"10.1.0.5"}, usages: []certv1.KeyUsage{certv1.UsageDigitalSignature, certv1.UsageServerAuth}}
	if change != nil {
		change(&q)
	}
	return q
}

// forPods is what a node asks for to be kubernetes.default to its pods.
func forPods(change func(*request)) request {
	q := kubelet(func(q *request) {
		q.dns = []string{"kubernetes", "kubernetes.default", "kubernetes.default.svc", "kubernetes.default.svc.cluster.local"}
		q.ips = []string{"10.152.183.1", "169.254.20.11"}
	})
	if change != nil {
		change(&q)
	}
	return q
}

func kubeAPI(change func(*request)) request {
	q := kubelet(func(q *request) {
		q.signer, q.cn, q.orgs, q.dns, q.ips = edgev1.SignerKubeAPIServing, "2k8s-kube-api:edge-1", nil, nil, []string{"127.0.0.1"}
	})
	if change != nil {
		change(&q)
	}
	return q
}

type env struct {
	r  *Reconciler
	ca *pki.CA
}

func newEnv(t *testing.T, objs ...client.Object) *env {
	t.Helper()
	ca, err := pki.NewCA("ca", pki.LoopbackOnly)
	if err != nil {
		t.Fatal(err)
	}
	core := node("core-1", "10.9.0.1")
	core.Status.Addresses = append(core.Status.Addresses, corev1.NodeAddress{Type: corev1.NodeExternalIP, Address: "198.51.100.1"})
	objs = append(objs,
		node("outside", "198.51.100.1", edgev1.LabelEdgeAgent),
		node("edge-1", "10.1.0.5", edgev1.LabelEdgeAgent, edgev1.LabelEdgeRole),
		node("edge-2", "10.1.0.6", edgev1.LabelEdgeAgent),
		node("other-site", "10.1.0.5", edgev1.LabelEdgeRole), // of KubeEdge
		core,
		node("kubernetes", "10.1.0.7", edgev1.LabelEdgeAgent),
		node("a.default.svc", "10.1.0.7", edgev1.LabelEdgeAgent),
		node("greedy", "10.9.0.1", edgev1.LabelEdgeAgent),
		node("greedier", "10.152.183.1", edgev1.LabelEdgeAgent),
		node("loop", "127.0.0.1", edgev1.LabelEdgeAgent),
	)
	c := fake.NewClientBuilder().WithScheme(nodes.Scheme()).WithStatusSubresource(&certv1.CertificateSigningRequest{}).WithObjects(objs...).Build()
	return &env{ca: ca, r: &Reconciler{Client: c, APIServer: func(context.Context) (*x509.Certificate, error) {
		return &x509.Certificate{DNSNames: []string{"kubernetes", "kubernetes.default.svc", "kubernetes.default.svc.cluster.local", "api.example.com"}, IPAddresses: []net.IP{net.IPv4(10, 152, 183, 1), net.IPv4(192, 0, 2, 1)}}, nil
	},
		PodSigner: certv1.KubeletServingSignerName,
		APIService: func(context.Context) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("10.152.183.1")}, nil
		},
		CA: func() *pki.CA { return ca }}}
}

// answer reconciles until nothing more happens, and returns the request with its answer.
func (e *env) answer(t *testing.T, q request) (*certv1.CertificateSigningRequest, time.Duration) {
	t.Helper()
	csr := q.build(t)
	if err := e.r.Client.Create(t.Context(), csr); err != nil {
		t.Fatal(err)
	}
	var again time.Duration
	for range 3 {
		res, err := e.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(csr)})
		if err != nil {
			t.Fatal(err)
		}
		again = res.RequeueAfter
	}
	if err := e.r.Client.Get(t.Context(), client.ObjectKeyFromObject(csr), csr); err != nil {
		t.Fatal(err)
	}
	return csr, again
}

func asNode(name string, ips ...string) func(*request) {
	return func(q *request) {
		q.user, q.cn, q.dns, q.ips = "system:node:"+name, "system:node:"+name, []string{name}, ips
	}
}

func TestAnswers(t *testing.T) {
	const approved, left, waits = "approved", "", "waits"
	tests := []struct {
		name string
		q    request
		want string // or a part of why it is denied
	}{
		{"kubelet", kubelet(nil), approved},
		{"kubelet with an RSA key", kubelet(func(q *request) { q.usages = append(q.usages, certv1.UsageKeyEncipherment) }), approved},
		{"kubelet, name only", kubelet(func(q *request) { q.ips = nil }), approved},

		{"another node's name", kubelet(func(q *request) { q.dns = []string{"edge-2"} }), "not the node's"},
		{"another node's identity", kubelet(func(q *request) { q.cn = "system:node:edge-2" }), "not the requester"},
		{"an edge node's from a core node", kubelet(func(q *request) { q.user = "system:node:core-1" }), "may not request"},
		{"an edge node's from a user", kubelet(func(q *request) { q.user, q.groups = "alice", nil }), "may not request"},
		{"not in the nodes' group", kubelet(func(q *request) { q.groups = nil }), "is not a node"},
		{"another organization", kubelet(func(q *request) { q.orgs = []string{"system:masters"} }), "organization"},
		{"one more organization", kubelet(func(q *request) { q.orgs = append(q.orgs, "system:masters") }), "organization"},
		{"client usage", kubelet(func(q *request) { q.usages = append(q.usages, certv1.UsageClientAuth) }), "usages"},
		{"no server usage", kubelet(func(q *request) { q.usages = q.usages[:1] }), "usages"},
		{"no names", kubelet(func(q *request) { q.dns, q.ips = nil, nil }), "no DNS name"},
		{"email", kubelet(func(q *request) { q.email = "a@b.c" }), "email"},
		{"URI", kubelet(func(q *request) { q.uri = "a" }), "URI"},
		{"the apiserver's name", kubelet(func(q *request) { q.dns = append(q.dns, "kubernetes.default.svc") }), "not those of default/kubernetes"},
		{"a short name of the apiserver", kubelet(func(q *request) { q.dns = append(q.dns, "kubernetes") }), "not the node's"},
		{"the pods' address", kubelet(func(q *request) { q.ips = append(q.ips, "169.254.20.11") }), "not a node's"},
		{"a node named as the apiserver", kubelet(asNode("kubernetes")), "could be another server's"},
		{"a node named as a Service", kubelet(asNode("a.default.svc")), "could be another server's"},
		{"a core node's IP", kubelet(asNode("greedy", "10.9.0.1")), "of core node core-1"},
		{"a core node's ExternalIP", kubelet(asNode("outside", "198.51.100.1")), "of core node core-1"},
		{"the apiserver's IP", kubelet(asNode("greedier", "10.152.183.1")), "the apiserver's"},
		{"loopback", kubelet(asNode("loop", "127.0.0.1")), "not a node's"},
		{"an address not reported yet", kubelet(func(q *request) { q.ips = []string{"10.1.0.9"} }), waits},
		{"an address never reported", kubelet(func(q *request) { q.ips, q.age = []string{"10.1.0.9"}, addressGrace }), "not among the InternalIPs"},
		{"no Node yet", kubelet(asNode("edge-3")), waits},
		{"a core node's", kubelet(asNode("core-1", "10.9.0.1")), left},
		{"a user's for no node", kubelet(func(q *request) { q.user, q.cn = "alice", "bob" }), left},
		{"another signer", kubelet(func(q *request) { q.signer = certv1.KubeAPIServerClientKubeletSignerName }), left},

		{"for pods", forPods(nil), approved},
		{"for pods, with an RSA key", forPods(func(q *request) { q.usages = append(q.usages, certv1.UsageKeyEncipherment) }), approved},
		{"for pods, no cluster domain", forPods(func(q *request) { q.dns = q.dns[:3] }), approved},
		{"for pods, another address of 2k8s-kube-api", forPods(func(q *request) { q.ips = q.ips[:1] }), approved},
		{"for pods, a name less", forPods(func(q *request) { q.dns = q.dns[1:] }), "not those of default/kubernetes"},
		{"for pods, a name twice", forPods(func(q *request) { q.dns = append(q.dns, "kubernetes") }), "not those of default/kubernetes"},
		{"for pods, the node's name too", forPods(func(q *request) { q.dns = append(q.dns, "edge-1") }), "not those of default/kubernetes"},
		{"for pods, another name of the apiserver", forPods(func(q *request) { q.dns[3] = "api.example.com" }), "not those of default/kubernetes"},
		{"for pods, another Service", forPods(func(q *request) { q.dns[3] = "web.default.svc.cluster.local" }), "not those of default/kubernetes"},
		{"for pods, another cluster's domain", forPods(func(q *request) { q.dns[3] = "kubernetes.default.svc.other" }), "clusterDomain"},
		{"for pods, the apiserver's own IP", forPods(func(q *request) { q.ips = append(q.ips, "192.0.2.1") }), "not one of default/kubernetes"},
		{"for pods, the node's IP", forPods(func(q *request) { q.ips = append(q.ips, "10.1.0.5") }), "not one of default/kubernetes"},
		{"for pods, without the Service's IP", forPods(func(q *request) { q.ips = q.ips[1:] }), "not all in it"},
		{"for pods, as another node", forPods(func(q *request) { q.cn = "system:node:edge-2" }), "not the requester"},
		{"for pods, another organization", forPods(func(q *request) { q.orgs = []string{"system:masters"} }), "organization"},
		{"for pods, as a client", forPods(func(q *request) { q.usages = append(q.usages, certv1.UsageClientAuth) }), "usages"},
		{"for pods, to be a CA", forPods(func(q *request) {
			q.more = func(cr *x509.CertificateRequest) {
				cr.ExtraExtensions = []pkix.Extension{{Id: asn1.ObjectIdentifier{2, 5, 29, 19}, Value: []byte{0x30, 3, 1, 1, 0xff}}}
			}
		}), "holds more"},
		{"for pods, a unit in the subject", forPods(func(q *request) {
			q.more = func(cr *x509.CertificateRequest) { cr.Subject.OrganizationalUnit = []string{"x"} }
		}), "holds more"},
		{"for pods, another common name first", forPods(func(q *request) {
			q.more = func(cr *x509.CertificateRequest) {
				cn := asn1.ObjectIdentifier{2, 5, 4, 3}
				cr.RawSubject, _ = asn1.Marshal(pkix.RDNSequence{{{Type: asn1.ObjectIdentifier{2, 5, 4, 10}, Value: "system:nodes"}}, {{Type: cn, Value: "admin"}}, {{Type: cn, Value: "system:node:edge-1"}}})
			}
		}), "holds more"},
		{"for pods, a SAN that Go does not read", forPods(func(q *request) {
			q.more = func(cr *x509.CertificateRequest) {
				names := []asn1.RawValue{{Class: asn1.ClassContextSpecific, Tag: 8, Bytes: []byte{42, 3}}} // a registered ID
				for _, n := range cr.DNSNames {
					names = append(names, asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 2, Bytes: []byte(n)})
				}
				for _, ip := range cr.IPAddresses {
					names = append(names, asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 7, Bytes: ip.To4()})
				}
				san, _ := asn1.Marshal(names)
				cr.DNSNames, cr.IPAddresses = nil, nil
				cr.ExtraExtensions = []pkix.Extension{{Id: asn1.ObjectIdentifier{2, 5, 29, 17}, Value: san}}
			}
		}), "holds more"},
		{"for pods, with an email", forPods(func(q *request) { q.email = "a@b.c" }), "email"},
		{"for pods, for an edge node by a user", forPods(func(q *request) { q.user, q.groups = "alice", nil }), "may not request"},
		{"for pods, by a core node", forPods(func(q *request) { q.user, q.cn = "system:node:core-1", "system:node:core-1" }), left},
		{"for pods, no Node yet", forPods(func(q *request) { q.user, q.cn = "system:node:edge-3", "system:node:edge-3" }), waits},

		{"2k8s-kube-api", kubeAPI(nil), approved},
		{"2k8s-kube-api of another node", kubeAPI(func(q *request) { q.cn = "2k8s-kube-api:edge-2" }), "subject"},
		{"2k8s-kube-api as a node", kubeAPI(func(q *request) { q.cn, q.orgs = "system:node:edge-1", []string{"system:nodes"} }), "subject"},
		{"2k8s-kube-api with a name", kubeAPI(func(q *request) { q.dns = []string{"localhost"} }), "names"},
		{"2k8s-kube-api with another IP", kubeAPI(func(q *request) { q.ips = []string{"10.1.0.5"} }), "names"},
		{"2k8s-kube-api with two IPs", kubeAPI(func(q *request) { q.ips = append(q.ips, "10.1.0.5") }), "names"},
		{"2k8s-kube-api as a client", kubeAPI(func(q *request) { q.usages = append(q.usages, certv1.UsageClientAuth) }), "usages"},
		{"2k8s-kube-api from a core node", kubeAPI(func(q *request) { q.user = "system:node:core-1" }), "not a 2k8s-edge node"},
		{"2k8s-kube-api from a user", kubeAPI(func(q *request) { q.user = "alice" }), "is not a node"},
		{"2k8s-kube-api, no Node yet", kubeAPI(func(q *request) { q.user = "system:node:edge-3" }), waits},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			csr, again := newEnv(t).answer(t, tt.q)
			if (again > 0) != (tt.want == waits) {
				t.Errorf("again after %s", again)
			}
			ours := tt.q.signer == edgev1.SignerKubeAPIServing
			switch c := csr.Status.Conditions; {
			case tt.want == left || tt.want == waits:
				if len(c) > 0 {
					t.Errorf("answered: %+v", c)
				}
			case tt.want == approved:
				if len(c) != 1 || c[0].Type != certv1.CertificateApproved || (len(csr.Status.Certificate) > 0) != ours {
					t.Errorf("not approved, or signed by the wrong one: %+v", csr.Status)
				}
			case len(c) != 1 || c[0].Type != certv1.CertificateDenied || !strings.Contains(c[0].Message, tt.want):
				t.Errorf("not denied for %q: %+v", tt.want, c)
			}
		})
	}
}

// Others use the signer too, and a node that asks another one is told.
func TestAnotherPodSigner(t *testing.T) {
	const signer = "example.com/serving"
	for name, tt := range map[string]struct {
		q    request
		want string
	}{
		"for pods":               {forPods(func(q *request) { q.signer = signer }), "approved"},
		"something else by us":   {kubelet(func(q *request) { q.signer = signer }), ""},
		"for a user":             {forPods(func(q *request) { q.signer, q.user, q.groups = signer, "alice", nil }), ""},
		"garbage in it":          {forPods(func(q *request) { q.signer, q.ips = signer, []string{"10.1.0.5"} }), "not one of default/kubernetes"},
		"from the other signer":  {forPods(nil), "set POD_SIGNER"},
		"a kubelet's, as before": {kubelet(nil), "approved"},
	} {
		e := newEnv(t)
		e.r.PodSigner = signer
		csr, _ := e.answer(t, tt.q)
		got := ""
		for _, c := range csr.Status.Conditions {
			if got = c.Message; c.Type == certv1.CertificateApproved {
				got = "approved"
			}
		}
		if (tt.want == "") != (got == "") || !strings.Contains(got, tt.want) || len(csr.Status.Certificate) > 0 {
			t.Errorf("%s: %q, want %q", name, got, tt.want)
		}
	}
}

// The Service's address is no kubelet's, also where the apiserver's certificate does not have it.
func TestServiceAddressOfAKubelet(t *testing.T) {
	e := newEnv(t)
	e.r.APIServer = func(context.Context) (*x509.Certificate, error) { return &x509.Certificate{}, nil }
	csr, _ := e.answer(t, kubelet(asNode("greedier", "10.152.183.1")))
	if !Has(csr, certv1.CertificateDenied) {
		t.Errorf("%+v", csr.Status)
	}
}

func TestSigns(t *testing.T) {
	e := newEnv(t)
	csr, _ := e.answer(t, kubeAPI(func(q *request) { q.seconds = ptr.To[int32](3600) }))
	certs, err := certutil.ParseCertsPEM(csr.Status.Certificate)
	if err != nil || len(certs) != 2 || !certs[1].Equal(e.ca.Cert) {
		t.Fatalf("not a certificate and its CA: %v", err)
	}
	if _, err := certs[0].Verify(x509.VerifyOptions{Roots: e.ca.Pool(), DNSName: "127.0.0.1"}); err != nil {
		t.Error(err)
	}
	if certs[0].IsCA || len(certs[0].ExtKeyUsage) != 1 || certs[0].Subject.String() != "CN=2k8s-kube-api:edge-1" {
		t.Errorf("signed %+v", certs[0])
	}
	if left := time.Until(certs[0].NotAfter); left > time.Hour {
		t.Errorf("an hour requested, %s given", left)
	}

	// It is renewed with a tenth of its life left at the latest: offline, that must do for a year.
	csr, _ = newEnv(t).answer(t, kubeAPI(nil))
	certs, err = certutil.ParseCertsPEM(csr.Status.Certificate)
	if err != nil {
		t.Fatal(err)
	}
	if left := time.Until(certs[0].NotAfter) / 10; left < 364*24*time.Hour {
		t.Errorf("a node may be offline for %s only", left)
	}
}

// An approval by hand does not make up for a request that is wrong.
func TestApprovedByHand(t *testing.T) {
	csr, _ := newEnv(t).answer(t, kubeAPI(func(q *request) { q.ips, q.approved = []string{"10.9.0.1"}, true }))
	if !Has(csr, certv1.CertificateFailed) || len(csr.Status.Certificate) > 0 {
		t.Fatalf("%+v", csr.Status)
	}
}

func TestNodeRemoved(t *testing.T) {
	named := func(name string, q request) *certv1.CertificateSigningRequest {
		csr := q.build(t)
		csr.Name = name
		return csr
	}
	bootstrap := func(q *request) {
		q.user, q.signer = "system:bootstrap:abcdef", certv1.KubeAPIServerClientKubeletSignerName
	}
	e := newEnv(t,
		named("client", kubelet(func(q *request) { asNode("gone")(q); bootstrap(q) })),
		named("serving", kubelet(asNode("gone"))),
		named("kube-api", kubeAPI(func(q *request) { q.user = "system:node:gone" })),
		named("later", kubelet(func(q *request) { asNode("gone")(q); q.age = -time.Hour })),
		named("other", kubelet(nil)))
	failed := false
	c := interceptor.NewClient(e.r.Client.(client.WithWatch), interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, o ...client.ListOption) error {
		if !failed {
			failed = true
			return apierrors.NewServiceUnavailable("away")
		}
		return c.List(ctx, l, o...)
	}})
	r := &NodeReconciler{Client: c, removed: map[string]time.Time{}}
	req := ctrl.Request{NamespacedName: client.ObjectKey{Name: "gone"}}
	if _, err := r.Reconcile(t.Context(), req); err == nil {
		t.Fatal("requests that may be left are no error")
	}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if len(r.removed) > 0 {
		t.Errorf("still kept: %v", r.removed)
	}
	var list certv1.CertificateSigningRequestList
	if err := r.Client.List(t.Context(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 2 || list.Items[0].Name != "later" || list.Items[1].Name != "other" {
		t.Errorf("left: %v", list.Items)
	}
}

func TestEdgeRole(t *testing.T) {
	e := newEnv(t, node("unlabelled", "10.1.0.8"))
	r := &NodeReconciler{Client: e.r.Client, Tunnels: controllertest.Down{"edge-2": true, "core-1": true}}
	for name, want := range map[string]bool{"edge-2": true, "unlabelled": true, "core-1": false} {
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: name}}); err != nil {
			t.Fatal(err)
		}
		var n corev1.Node
		if err := r.Client.Get(t.Context(), client.ObjectKey{Name: name}, &n); err != nil {
			t.Fatal(err)
		}
		if _, ok := n.Labels[edgev1.LabelEdgeRole]; ok != want {
			t.Errorf("%s has the edge role: %v", name, ok)
		}
	}
}

// TestConversion: a KubeEdge node gets the certificates of a 2k8s-edge node once it is being converted.
func TestConversion(t *testing.T) {
	for _, q := range []request{kubelet(asNode("a", "10.1.0.8")), kubeAPI(func(q *request) { q.user, q.cn = "system:node:a", edgev1.KubeAPINamePrefix+"a" })} {
		for label, want := range map[string]bool{edgev1.LabelConversion: true, edgev1.LabelEdgeRole: false} {
			csr, _ := newEnv(t, node("a", "10.1.0.8", label)).answer(t, q)
			c := csr.Status.Conditions
			if approved := len(c) == 1 && c[0].Type == certv1.CertificateApproved; approved != want {
				t.Errorf("%s, %s: %+v", q.signer, label, c)
			}
		}
	}
}

func TestWasEdge(t *testing.T) {
	for _, tt := range []struct {
		labels []string
		want   bool
	}{{nil, false}, {[]string{edgev1.LabelEdgeAgent}, true}, {[]string{edgev1.LabelEdgeRole}, true}} {
		if got := wasEdge(node("a", "10.0.0.1", tt.labels...)); got != tt.want {
			t.Errorf("%v: %v", tt.labels, got)
		}
	}
}
