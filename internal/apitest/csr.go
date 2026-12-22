package apitest

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"slices"
	"time"

	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/pki"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

// setRequester records who made a certificate request, as the apiserver does.
func setRequester(u *unstructured.Unstructured, req Request) error {
	delete(u.Object, "status")
	groups := append(slices.Clone(req.Groups), "system:authenticated")
	return errors.Join(unstructured.SetNestedField(u.Object, req.User, "spec", "username"),
		unstructured.SetNestedStringSlice(u.Object, groups, "spec", "groups"))
}

// checkSigner is the admission of approvals and certificates: they need a right to the signer.
func (s *Server) checkSigner(csr *unstructured.Unstructured, req Request) error {
	verb := map[string]string{"approval": "approve", "status": "sign"}[req.Subresource]
	if req.Resource != CSRs.Resource || verb == "" || s.Authorize == nil {
		return nil
	}
	signer, _, _ := unstructured.NestedString(csr.Object, "spec", "signerName")
	r := Request{User: req.User, Groups: req.Groups, Verb: verb, Group: CSRs.Group, Resource: "signers", Name: signer}
	if !s.Authorize(r) {
		return apierrors.NewForbidden(CSRs.GroupResource(), req.Name, errors.New(r.String()))
	}
	return nil
}

// ControllerManager is what kube-controller-manager does with certificate requests, until ctx
// ends: it approves the kubelets' client certificates by RBAC, and signs those approved.
func (s *Server) ControllerManager(ctx context.Context, ca *tunneltest.CA) error {
	for {
		s.mu.Lock()
		changed := s.changed
		var csrs []certv1.CertificateSigningRequest
		for _, u := range s.objs[CSRs] {
			var csr certv1.CertificateSigningRequest
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &csr); err != nil {
				panic(err)
			}
			csrs = append(csrs, csr)
		}
		s.mu.Unlock()
		for i := range csrs {
			if s.handle(&csrs[i], ca) {
				s.Put(&csrs[i])
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		}
	}
}

// handle answers a request; it reports whether it changed it.
func (s *Server) handle(csr *certv1.CertificateSigningRequest, ca *tunneltest.CA) bool {
	cr, err := pki.ParseRequest(csr.Spec.Request)
	if err != nil || len(csr.Status.Certificate) > 0 {
		return false
	}
	client := csr.Spec.SignerName == certv1.KubeAPIServerClientKubeletSignerName
	if len(csr.Status.Conditions) == 0 && client {
		may := func(subresource string) bool {
			return s.Authorize == nil || s.Authorize(Request{User: csr.Spec.Username, Groups: csr.Spec.Groups, Verb: "create",
				Group: CSRs.Group, Resource: CSRs.Resource, Subresource: subresource})
		}
		if _, ok := edgev1.NodeOfUser(cr.Subject.CommonName); ok && slices.Equal(cr.Subject.Organization, []string{edgev1.NodesGroup}) &&
			(cr.Subject.CommonName == csr.Spec.Username && may("selfnodeclient") || may("nodeclient")) {
			csr.Status.Conditions = []certv1.CertificateSigningRequestCondition{{Type: certv1.CertificateApproved, Status: corev1.ConditionTrue, Reason: "AutoApproved"}}
			return true
		}
	}
	if len(csr.Status.Conditions) != 1 || csr.Status.Conditions[0].Type != certv1.CertificateApproved ||
		!client && csr.Spec.SignerName != certv1.KubeletServingSignerName {
		return false
	}
	usage := x509.ExtKeyUsageServerAuth
	if client {
		usage = x509.ExtKeyUsageClientAuth
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: cr.Subject, DNSNames: cr.DNSNames, IPAddresses: cr.IPAddresses,
		NotBefore: time.Now().Add(-5 * time.Minute), NotAfter: ca.Cert.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
	}, ca.Cert, cr.PublicKey, ca.Key)
	if err != nil {
		panic(err)
	}
	csr.Status.Certificate = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return true
}
