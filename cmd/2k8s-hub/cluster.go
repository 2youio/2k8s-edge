package main

import (
	"context"
	"crypto/x509"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	certutil "k8s.io/client-go/util/cert"
)

// clientCAs returns the CAs of the nodes' client certificates: those in file or, without one,
// those that the apiserver takes, which it publishes itself.
func clientCAs(ctx context.Context, client kubernetes.Interface, file string) (*x509.CertPool, error) {
	if file != "" {
		return certutil.NewPool(file)
	}
	const namespace, name, key = metav1.NamespaceSystem, "extension-apiserver-authentication", "client-ca-file"
	cm, err := client.CoreV1().ConfigMaps(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("the CA of the nodes' client certificates, for want of --client-ca: %w", err)
	}
	pool, err := certutil.NewPoolFromBytes([]byte(cm.Data[key]))
	if err != nil {
		return nil, fmt.Errorf("the CA of the nodes' client certificates, for want of --client-ca: %s in ConfigMap %s/%s: %w", key, namespace, name, err)
	}
	return pool, nil
}

// localClient talks to the apiserver at an address, whatever the kubeconfig says. Every
// apiserver has the name kubernetes.default.svc in its certificate.
func localClient(rc *rest.Config, apiserver string) (kubernetes.Interface, error) {
	rc = rest.CopyConfig(rc)
	rc.Host = "https://" + apiserver
	rc.ServerName = "kubernetes.default.svc"
	return kubernetes.NewForConfig(rc)
}
