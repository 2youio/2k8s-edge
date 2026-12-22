package serving

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	certutil "k8s.io/client-go/util/cert"
	"k8s.io/client-go/util/keyutil"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/apitest"
	"github.com/2youio/2k8s-edge/internal/pki"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

// files is a state directory, and the apiserver the certificates come from.
type files struct {
	t      *testing.T
	dir    string
	api    *apitest.Server
	client kubernetes.Interface
}

func newFiles(t *testing.T) *files {
	f := &files{t: t, dir: filepath.Join(t.TempDir(), "pki"), api: apitest.New()}
	f.api.Users["t"] = authnv1.UserInfo{Username: "system:node:edge-1"}
	srv := httptest.NewTLSServer(f.api)
	t.Cleanup(srv.Close)
	client, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL, BearerToken: "t", TLSClientConfig: rest.TLSClientConfig{Insecure: true}})
	if err != nil {
		t.Fatal(err)
	}
	f.client = client
	return f
}

func (f *files) new() *Certs {
	f.t.Helper()
	c, err := New(f.dir, f.client)
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *files) localCA() *x509.CertPool {
	f.t.Helper()
	p, err := certutil.NewPool(filepath.Join(f.dir, LocalCAFile))
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

// trusted reports whether a client that trusts roots accepts what c serves.
func (f *files) trusted(c *Certs, roots *x509.CertPool) bool {
	f.t.Helper()
	cert, err := c.Get()
	if err != nil {
		f.t.Fatal(err)
	}
	chain := x509.NewCertPool()
	var leaf *x509.Certificate
	for i, der := range cert.Certificate {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			f.t.Fatal(err)
		}
		if i == 0 {
			leaf = parsed
		} else {
			chain.AddCert(parsed)
		}
	}
	_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: chain, DNSName: "127.0.0.1"})
	return err == nil
}

// signer signs every request with ca until the test ends, and returns how many there were.
func (f *files) signer(ca *pki.CA, ttl time.Duration) *atomic.Int32 {
	var n atomic.Int32
	tunneltest.Run(f.t, func(ctx context.Context) error {
		for ; ctx.Err() == nil; time.Sleep(5 * time.Millisecond) {
			list, err := f.client.CertificatesV1().CertificateSigningRequests().List(ctx, metav1.ListOptions{})
			if err != nil {
				continue
			}
			for _, csr := range list.Items {
				if len(csr.Status.Certificate) > 0 {
					continue
				}
				cr, err := pki.ParseRequest(csr.Spec.Request)
				if err != nil {
					return err
				}
				if csr.Spec.SignerName != edgev1.SignerKubeAPIServing || cr.Subject.CommonName != edgev1.KubeAPINamePrefix+"edge-1" ||
					len(cr.IPAddresses) != 1 || !cr.IPAddresses[0].Equal(pki.Loopback) || len(cr.DNSNames) != 0 {
					return errors.New("not what the hub signs")
				}
				cert, err := ca.Issue(pki.Leaf{CommonName: cr.Subject.CommonName, IPs: cr.IPAddresses}, cr.PublicKey, ttl)
				if err != nil {
					return err
				}
				csr.Status.Conditions = []certv1.CertificateSigningRequestCondition{{Type: certv1.CertificateApproved, Status: corev1.ConditionTrue}}
				csr.Status.Certificate = pki.EncodeCerts(cert, ca.Cert)
				f.api.Put(&csr)
				n.Add(1)
			}
		}
		return nil
	})
	return &n
}

func run(t *testing.T, c *Certs) (stop func()) {
	return tunneltest.Run(t, func(ctx context.Context) error { c.Run(ctx, "edge-1"); return nil })
}

func newCA(t *testing.T) *pki.CA {
	t.Helper()
	ca, err := pki.NewCA("edge", pki.LoopbackOnly)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

func TestFromTheFirstStartToTheEdgeCA(t *testing.T) {
	f, ca := newFiles(t), newCA(t)
	n := f.signer(ca, pki.LeafTTL)
	c := f.new()
	kubelet := f.localCA() // as the kubelet read it at its start
	if !f.trusted(c, kubelet) || f.trusted(c, ca.Pool()) {
		t.Fatal("not served with the node's CA before the node has joined")
	}
	stop := run(t, c)
	tunneltest.Eventually(t, func() bool { return f.trusted(c, ca.Pool()) })
	if !f.trusted(c, kubelet) {
		t.Fatal("the kubelet no longer trusts the listener")
	}
	stop()

	c = f.new() // without a request
	if !f.trusted(c, kubelet) || !f.trusted(c, ca.Pool()) || n.Load() != 1 {
		t.Fatalf("a restart lost the certificate, or requested another: %d", n.Load())
	}
	if st, _ := os.Stat(filepath.Join(f.dir, "local-ca.key")); st.Mode() != 0o600 {
		t.Errorf("mode of the CA's key: %s", st.Mode())
	}
}

func TestRenews(t *testing.T) {
	f, ca := newFiles(t), newCA(t)
	n := f.signer(ca, 3*time.Second)
	c := f.new()
	run(t, c)
	tunneltest.Eventually(t, func() bool { return n.Load() >= 2 && f.trusted(c, ca.Pool()) })
}

// store writes the files that the last run left.
func (f *files) store(cert *tls.Certificate, more ...*x509.Certificate) {
	f.t.Helper()
	key, err := keyutil.MarshalPrivateKeyToPEM(cert.PrivateKey)
	if err != nil {
		f.t.Fatal(err)
	}
	f.write(append(key, pki.EncodeCerts(append([]*x509.Certificate{cert.Leaf}, more...)...)...))
}

func (f *files) write(b []byte) {
	f.t.Helper()
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	tunneltest.Write(f.t, f.dir, storeName+"-current.pem", b)
}

func TestFallsBackToTheNodesCA(t *testing.T) {
	ca := newCA(t)
	leaf := func(ttl time.Duration) *tls.Certificate {
		c, err := ca.NewLeaf(pki.Leaf{CommonName: "a", IPs: []net.IP{pki.Loopback}}, ttl)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	for name, store := range map[string]func(*files){
		"expired":        func(f *files) { f.store(leaf(-time.Minute), ca.Cert) },
		"without its CA": func(f *files) { f.store(leaf(time.Hour)) },
		"not with a CA":  func(f *files) { l := leaf(time.Hour); f.store(l, l.Leaf) },
		"garbage":        func(f *files) { f.write([]byte("garbage")) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFiles(t)
			store(f)
			if c := f.new(); !f.trusted(c, f.localCA()) {
				t.Fatal("not trusted")
			}
		})
	}
}

func TestLocalCA(t *testing.T) {
	f := newFiles(t)
	f.new()
	old := f.localCA()
	certFile, keyFile := filepath.Join(f.dir, LocalCAFile), filepath.Join(f.dir, "local-ca.key")
	cert, _ := os.ReadFile(certFile)
	key, _ := os.ReadFile(keyFile)
	ca, err := pki.ParseCA(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	// The CA of a node that has been up for nine years: the next start renews it.
	aged := *ca.Cert
	aged.NotAfter = time.Now().Add(time.Minute)
	der, err := x509.CreateCertificate(nil, &aged, &aged, ca.Key.Public(), ca.Key)
	if err != nil {
		t.Fatal(err)
	}
	agedCert, _ := x509.ParseCertificate(der)
	tunneltest.Write(t, f.dir, LocalCAFile, pki.EncodeCerts(agedCert))
	c := f.new()
	if b, _ := os.ReadFile(certFile); string(b) == string(pki.EncodeCerts(agedCert)) {
		t.Fatal("not renewed")
	}
	if !f.trusted(c, old) || !f.trusted(c, f.localCA()) {
		t.Fatal("a renewed CA is another CA")
	}

	if err := os.Remove(keyFile); err != nil {
		t.Fatal(err)
	}
	if _, err := New(f.dir, f.client); err == nil {
		t.Fatal("a CA without its key accepted")
	}
}
