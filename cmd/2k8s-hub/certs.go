package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"net"
	"strings"
	"time"

	certv1 "k8s.io/api/certificates/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"

	"github.com/2youio/2k8s-edge/internal/castore"
	"github.com/2youio/2k8s-edge/internal/hubtls"
)

// certOptions are the flags about certificates.
type certOptions struct {
	tunnelNames, caNamespaces []string
	podSigner                 *string
}

func certFlags(fs *flag.FlagSet) *certOptions {
	o := &certOptions{podSigner: fs.String("pod-signer", certv1.KubeletServingSignerName,
		"signer of the certificates that edge nodes show their pods as kubernetes.default; the hub needs the right to approve for it, the nodes the same --pod-signer")}
	list := func(name, usage string, to *[]string) {
		fs.Func(name, usage, func(s string) error {
			*to = strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' })
			return nil
		})
	}
	list("tunnel-names", "comma-separated DNS names and IPs of the tunnel's certificate: those in the edges' --hub-url, and that of --kubelet-proxy-listen", &o.tunnelNames)
	list("kube-api-ca-namespaces", "comma-separated namespaces that get the ConfigMap "+castore.KubeAPICA+" too, for the edge's pods", &o.caNamespaces)
	return o
}

func (o *certOptions) check() error {
	if len(o.tunnelNames) == 0 {
		return errors.New("--tunnel-names is required")
	}
	for _, name := range o.tunnelNames {
		if net.ParseIP(name) == nil && len(validation.IsDNS1123Subdomain(name)) > 0 && len(validation.IsWildcardDNS1123Subdomain(name)) > 0 {
			return fmt.Errorf("--tunnel-names: %q is neither a DNS name nor an IP", name)
		}
	}
	if *o.podSigner == "" {
		return errors.New("--pod-signer must not be empty")
	}
	return nil
}

func (o *certOptions) hub(client kubernetes.Interface, namespace string) *hubtls.Certs {
	return &hubtls.Certs{Store: &castore.Store{Client: client, Namespace: namespace, Name: castore.HubCA}, Names: o.tunnelNames}
}

// apiserverCert returns the certificate that the apiserver serves. What it says is only used to
// refuse certificates, so it is not verified.
func apiserverCert(ctx context.Context, dial func(context.Context) (net.Conn, error)) (*x509.Certificate, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	c := tls.Client(conn, &tls.Config{InsecureSkipVerify: true})
	if err := c.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	return c.ConnectionState().PeerCertificates[0], nil
}
