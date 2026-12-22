// Package castore keeps a CA in a Secret, and its certificate in a ConfigMap of the same name.
package castore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	certutil "k8s.io/client-go/util/cert"
	"k8s.io/client-go/util/retry"

	"github.com/2youio/2k8s-edge/internal/pki"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// The CAs of 2k8s-edge.
const (
	// HubCA signs the hubs' certificates: that of the tunnel listener and that between peers.
	HubCA = "2k8s-hub-ca"
	// KubeAPICA signs the certificates of the edges' local listeners.
	KubeAPICA = "2k8s-kube-api-ca"
	// CertKey is the ConfigMaps' key.
	CertKey = "ca.crt"
)

// Store is one CA. Several hubs may use it at the same time: they all get the same CA.
type Store struct {
	Client     kubernetes.Interface
	Namespace  string
	Name       string // of the Secret, the ConfigMap and the CA
	Constraint pki.Constraint
	// Namespaces get the ConfigMap too.
	Namespaces []string
}

// Keep makes the CA if there is none, renews it in time and publishes it, trying until it can
// and looking again after each period, until ctx ends. use gets the CA each time.
func (s *Store) Keep(ctx context.Context, period time.Duration, log *slog.Logger, use func(*pki.CA) error) {
	tunnel.Retry(ctx, tunnel.Backoff{Min: time.Second, Max: 10 * time.Second}, func(ctx context.Context, up func()) error {
		for {
			if err := s.keep(ctx, use); err != nil {
				return err
			}
			up()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(period):
			}
		}
	}, func(err error, d time.Duration) { log.Error("CA", "name", s.Name, "err", err, "retry_in", d) })
}

func (s *Store) keep(ctx context.Context, use func(*pki.CA) error) error {
	ca, err := s.CA(ctx)
	if err != nil {
		return err
	}
	if err := use(ca); err != nil {
		return err
	}
	errs := []error{s.publish(ctx, ca, s.Namespace)}
	for _, ns := range s.Namespaces { // one that fails does not hold up the others
		errs = append(errs, s.publish(ctx, ca, ns))
	}
	return errors.Join(errs...)
}

// CA returns the CA, which it makes if there is none, and renews in time.
func (s *Store) CA(ctx context.Context) (ca *pki.CA, err error) {
	// Another hub may be first: then take what it wrote.
	taken := func(err error) bool { return apierrors.IsAlreadyExists(err) || apierrors.IsConflict(err) }
	err = retry.OnError(retry.DefaultRetry, taken, func() error {
		ca, err = s.ca(ctx)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("Secret %s/%s: %w", s.Namespace, s.Name, err)
	}
	return ca, nil
}

func (s *Store) ca(ctx context.Context) (*pki.CA, error) {
	secrets := s.Client.CoreV1().Secrets(s.Namespace)
	sec, err := secrets.Get(ctx, s.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		ca, err := pki.NewCA(s.Name, s.Constraint)
		if err != nil {
			return nil, err
		}
		sec = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: s.Name}, Type: corev1.SecretTypeTLS}
		if err := setCA(sec, ca); err != nil {
			return nil, err
		}
		_, err = secrets.Create(ctx, sec, metav1.CreateOptions{})
		return ca, err
	}
	if err != nil {
		return nil, err
	}
	ca, err := pki.ParseCA(sec.Data[corev1.TLSCertKey], sec.Data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return nil, err
	}
	ca, renewed, err := ca.Renew()
	if err != nil || !renewed {
		return ca, err
	}
	if err := setCA(sec, ca); err != nil {
		return nil, err
	}
	_, err = secrets.Update(ctx, sec, metav1.UpdateOptions{})
	return ca, err
}

func setCA(sec *corev1.Secret, ca *pki.CA) error {
	cert, key, err := ca.Encode()
	if err != nil {
		return err
	}
	sec.Data = map[string][]byte{corev1.TLSCertKey: cert, corev1.TLSPrivateKeyKey: key}
	return nil
}

// publish writes the CA's certificate to the ConfigMap in a namespace.
func (s *Store) publish(ctx context.Context, ca *pki.CA, namespace string) error {
	want := string(pki.EncodeCerts(ca.Cert))
	cms := s.Client.CoreV1().ConfigMaps(namespace)
	cm, err := cms.Get(ctx, s.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = cms.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: s.Name},
			Data: map[string]string{CertKey: want}}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) { // by another hub, with the same CA
			err = nil
		}
	} else if err == nil && cm.Data[CertKey] != want {
		cm.Data = map[string]string{CertKey: want}
		_, err = cms.Update(ctx, cm, metav1.UpdateOptions{})
	}
	if err != nil {
		return fmt.Errorf("ConfigMap %s/%s: %w", namespace, s.Name, err)
	}
	return nil
}

// Published reads the certificate that a Store has published, in PEM.
func Published(ctx context.Context, client kubernetes.Interface, namespace, name string) ([]byte, error) {
	cm, err := client.CoreV1().ConfigMaps(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	b := []byte(cm.Data[CertKey])
	certs, err := certutil.ParseCertsPEM(b)
	if err != nil {
		return nil, fmt.Errorf("ConfigMap %s/%s: %w", namespace, name, err)
	}
	if !certs[0].IsCA {
		return nil, fmt.Errorf("ConfigMap %s/%s: not a CA's certificate", namespace, name)
	}
	return b, nil
}
