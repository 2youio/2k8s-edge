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
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/certificate"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/atomicfile"
	"github.com/2youio/2k8s-edge/internal/pki"
)

const (
	// LocalCAFile is the certificate the kubelet's kubeconfig trusts.
	LocalCAFile = "local-ca.crt"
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
	local, err := LoadCA(dir, LocalCAFile, "2k8s-kube-api local CA", pki.LoopbackOnly)
	if err != nil {
		return nil, err
	}
	// The kubelet may never get to join, and the node may be offline for long.
	first, err := local.NewLeaf(pki.Leaf{CommonName: storeName, IPs: []net.IP{pki.Loopback}}, pki.CATTL)
	if err != nil {
		return nil, err
	}
	store, err := certificate.NewFileStore(storeName, dir, dir, "", "")
	if err != nil {
		return nil, err
	}
	c := &Certs{local: local, first: first}
	cfg := &certificate.Config{
		ClientsetFn:      func(*tls.Certificate) (kubernetes.Interface, error) { return client, nil },
		SignerName:       edgev1.SignerKubeAPIServing,
		GetTemplate:      c.request.Load,
		GetUsages:        certificate.DefaultKubeletServingGetUsages,
		CertificateStore: store,
	}
	if c.manager, err = certificate.NewManager(cfg); err != nil {
		slog.Warn("the last serving certificate is of no use, requesting another", "err", err)
		if err := os.Remove(store.CurrentPath()); err != nil {
			return nil, err
		}
		if c.manager, err = certificate.NewManager(cfg); err != nil {
			return nil, err
		}
	}
	return c, nil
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

// LoadCA returns the node's own CA in file, a .crt with a .key beside it, which it makes if there is
// none. It renews the CA only here: clients keep the one they read, and both are good.
func LoadCA(dir, file, name string, c pki.Constraint) (*pki.CA, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	certFile := filepath.Join(dir, file)
	keyFile := strings.TrimSuffix(certFile, ".crt") + ".key"
	cert, err := os.ReadFile(certFile)
	if errors.Is(err, fs.ErrNotExist) {
		ca, err := pki.NewCA(name, c)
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
