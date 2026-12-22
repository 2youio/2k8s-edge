// Package serving gets 2k8s-kube-api the certificates of its local listener. A CA of the node's
// own, which the kubelet trusts, is there from the first start. Later the cluster's edge CA, which
// pods trust, signs them, and comes cross-signed by the node's.
package serving

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/certificate"
	"k8s.io/utils/ptr"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/atomicfile"
	"github.com/2youio/2k8s-edge/internal/pki"
)

const (
	// LocalCAFile is the certificate the kubelet's kubeconfig trusts.
	LocalCAFile = "local-ca.crt"
	localCAKey  = "local-ca.key"
	// storeName starts the names of the files with the edge CA's certificates.
	storeName = "serving"
)

// Certs are the certificates of the local listener.
type Certs struct {
	local   *pki.CA
	first   *tls.Certificate // signed by local; served while there is no other
	manager certificate.Manager
	request atomic.Pointer[x509.CertificateRequest] // nil until Run

	mu     sync.Mutex
	from   *tls.Certificate // the manager's certificate that served was made of
	served *tls.Certificate
}

// New loads from dir the node's CA, which it makes if there is none, and the certificate
// issued last. Run gets the next ones with client.
func New(dir string, client kubernetes.Interface) (*Certs, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	local, err := localCA(dir)
	if err != nil {
		return nil, err
	}
	// The kubelet may never get to join, and the node may be offline for long.
	first, err := local.NewLeaf(pki.Leaf{CommonName: storeName, IPs: []net.IP{pki.Loopback}}, pki.CATTL)
	if err != nil {
		return nil, err
	}
	c := &Certs{local: local, first: first}
	c.manager, err = NewManager(dir, storeName, nil, &certificate.Config{
		ClientsetFn: func(*tls.Certificate) (kubernetes.Interface, error) { return client, nil },
		SignerName:  edgev1.SignerKubeAPIServing,
		GetTemplate: c.request.Load,
	})
	if err != nil {
		return nil, err
	}
	return c, nil
}

// NewManager completes cfg for a server's certificates, which are kept in dir in files that begin
// with name. A damaged file is dropped; one that cannot be read is an error. good may be nil.
func NewManager(dir, name string, good *Good, cfg *certificate.Config) (certificate.Manager, error) {
	files, err := certificate.NewFileStore(name, dir, dir, "", "")
	if err != nil {
		return nil, err
	}
	cfg.GetUsages, cfg.CertificateStore = certificate.DefaultKubeletServingGetUsages, files
	if good != nil {
		cfg.CertificateStore = checkedStore{files, good}
		client := cfg.ClientsetFn
		cfg.ClientsetFn = func(cur *tls.Certificate) (kubernetes.Interface, error) { // asked before each request
			if err := good.hold(); err != nil {
				return nil, err
			}
			return client(cur)
		}
	}
	m, err := certificate.NewManager(cfg)
	if err == nil {
		return m, nil
	}
	// A disk's error may pass, and an offline node gets no other certificate.
	if b, rerr := os.ReadFile(files.CurrentPath()); rerr != nil {
		return nil, err
	} else if _, bad := tls.X509KeyPair(b, b); bad == nil {
		return nil, err
	}
	slog.Warn("the last serving certificate is of no use, requesting another", "name", name, "err", err)
	if err := os.Remove(files.CurrentPath()); err != nil {
		return nil, err
	}
	return certificate.NewManager(cfg)
}

// refusedHold is how long no other certificate is asked for after one that was refused: its signer
// would hardly give a better one, and the requests of many nodes stay in the cluster for an hour.
const refusedHold = time.Hour

// Good tells which certificates may be used. A new one that Check refuses does not take the place of
// the last one, and the manager asks for another after refusedHold.
type Good struct {
	Check func(*tls.Certificate) error
	last  atomic.Pointer[tls.Certificate]
	until atomic.Pointer[time.Time] // no request before
}

func (g *Good) hold() error {
	if t := g.until.Load(); t != nil && time.Now().Before(*t) {
		return fmt.Errorf("the last one was refused: no other is asked for until %s, or a restart", t.Format(time.RFC3339))
	}
	return nil
}

// Last returns the certificate stored last, also if it has expired, nil if there is none.
func (g *Good) Last() *tls.Certificate { return g.last.Load() }

type checkedStore struct {
	certificate.Store
	good *Good
}

func (s checkedStore) Current() (*tls.Certificate, error) {
	cert, err := s.Store.Current()
	if err != nil {
		return nil, err
	}
	if err := s.good.Check(cert); err != nil {
		none := certificate.NoCertKeyError(err.Error())
		return nil, &none
	}
	s.good.last.Store(cert)
	return cert, nil
}

func (s checkedStore) Update(cert, key []byte) (*tls.Certificate, error) {
	c, err := tls.X509KeyPair(cert, key)
	if err != nil {
		return nil, err
	}
	if err := s.good.Check(&c); err != nil {
		s.good.until.Store(ptr.To(time.Now().Add(wait.Jitter(refusedHold, 0.2))))
		return nil, err
	}
	stored, err := s.Store.Update(cert, key)
	if err == nil {
		s.good.last.Store(stored)
	}
	return stored, err
}

// Run requests certificates for a node, and renews them, until ctx ends.
func (c *Certs) Run(ctx context.Context, node string) {
	c.request.Store(&x509.CertificateRequest{Subject: pkix.Name{CommonName: edgev1.KubeAPINamePrefix + node}, IPAddresses: []net.IP{pki.Loopback}})
	c.manager.Start()
	<-ctx.Done()
	c.manager.Stop()
}

// Get returns the certificate to serve.
func (c *Certs) Get() (*tls.Certificate, error) {
	cur := c.manager.Current()
	if cur == nil { // none yet, or the node was offline past its end
		return c.first, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cur != c.from {
		served, err := c.withLocalCA(cur)
		if err != nil {
			slog.Error("serving the node's own certificate: that of the edge CA is of no use", "err", err)
			served = c.first
		}
		c.from, c.served = cur, served
	}
	return c.served, nil
}

// withLocalCA is cert, issued with the edge CA behind it, with that CA cross-signed by the node's.
func (c *Certs) withLocalCA(cert *tls.Certificate) (*tls.Certificate, error) {
	if len(cert.Certificate) != 2 {
		return nil, errors.New("not issued with its CA")
	}
	ca, err := x509.ParseCertificate(cert.Certificate[1])
	if err != nil {
		return nil, err
	}
	cross, err := c.local.CrossSign(ca)
	if err != nil {
		return nil, err
	}
	out := *cert
	out.Certificate = [][]byte{cert.Certificate[0], cross.Raw}
	return &out, nil
}

// localCA renews the CA only here: a kubelet keeps the one it read, and both are good.
func localCA(dir string) (*pki.CA, error) {
	certFile, keyFile := filepath.Join(dir, LocalCAFile), filepath.Join(dir, localCAKey)
	cert, err := os.ReadFile(certFile)
	if errors.Is(err, fs.ErrNotExist) {
		ca, err := pki.NewCA("2k8s-kube-api local CA", pki.LoopbackOnly)
		if err != nil {
			return nil, err
		}
		return ca, writeCA(ca, certFile, keyFile)
	}
	if err != nil {
		return nil, err
	}
	key, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, err
	}
	ca, err := pki.ParseCA(cert, key)
	if err != nil {
		return nil, err
	}
	ca, renewed, err := ca.Renew()
	if err != nil || !renewed {
		return ca, err
	}
	return ca, writeCA(ca, certFile, keyFile)
}

// writeCA writes the certificate last: with it the CA is whole.
func writeCA(ca *pki.CA, certFile, keyFile string) error {
	cert, key, err := ca.Encode()
	if err != nil {
		return err
	}
	if err := atomicfile.Write(keyFile, key, 0o600); err != nil {
		return err
	}
	return atomicfile.Write(certFile, cert, 0o644)
}
