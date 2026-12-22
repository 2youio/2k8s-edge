package clustercheck

import (
	"cmp"
	"context"
	"crypto/x509"
	"fmt"
	"slices"
	"time"

	authzv1 "k8s.io/api/authorization/v1"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
	certutil "k8s.io/client-go/util/cert"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/csr"
	"github.com/2youio/2k8s-edge/internal/pki"
	"github.com/2youio/2k8s-edge/internal/podway"
	"github.com/2youio/2k8s-edge/internal/redirect"
)

// The conditions.
const (
	KubeletAccess    corev1.PodConditionType = "edge.2you.io/KubeletAccess"
	PodAccess        corev1.PodConditionType = "edge.2you.io/PodAccess"
	NodeCertificates corev1.PodConditionType = "edge.2you.io/NodeCertificates"
	PodCertificates  corev1.PodConditionType = "edge.2you.io/PodCertificates"
	Authorization    corev1.PodConditionType = "edge.2you.io/Authorization"
)

const noAccess = "exec, logs, port-forward and metrics do not reach edge nodes: "

// Redirect checks that what this host dials at the kubelet port of the edge nodes arrives at this hub.
func Redirect(port uint16) Check {
	return Check{Type: KubeletAccess, Run: func(ctx context.Context) Result {
		if err := redirect.Probe(ctx, redirect.Loopbacks()[0], port); err != nil {
			return missing("NoRedirect", noAccess+"what this host dials at port %d, that of the edge nodes' kubelets, does not arrive at 2k8s-hub: %v. "+
				"See the log of the container redirect", port, err)
		}
		message := fmt.Sprintf("what this host dials at port %d arrives at 2k8s-hub", port)
		const unseen = ". Not checked: that its kube-apiserver dials the InternalIP of nodes and has no egress selector"
		if hosts := redirect.Loopbacks(); len(hosts) == 1 {
			return ok(message + ", by IPv4 alone: the host has no IPv6" + unseen)
		} else if redirect.Probe(ctx, hosts[1], port) != nil {
			return ok(message + ", by IPv4 alone: edge nodes with an IPv6 InternalIP cannot be reached. See the log of the container redirect")
		}
		return ok(message + unseen)
	}}
}

// Pods checks that what this host dials at pods of edge nodes arrives at this hub, if it is to.
func Pods(c podway.Config) Check {
	return Check{Type: PodAccess, Run: func(ctx context.Context) Result {
		if len(c.Ranges) == 0 {
			return unknown("TurnedOff", "webhooks, aggregated APIs and proxies do not reach pods on edge nodes: --pod-ranges is not set")
		}
		if err := redirect.Probe(ctx, c.Probe().Addr().String(), c.Port); err != nil {
			return missing("NoWay", "webhooks, aggregated APIs and proxies do not reach pods on edge nodes: a connection that this host opens as if to such a pod does not arrive at 2k8s-hub: %v. "+
				"See the log of the container redirect", err)
		}
		return ok("what this host dials at pods of edge nodes arrives at 2k8s-hub")
	}}
}

const (
	// answerTime is how long a request for a certificate may be unanswered.
	answerTime = 2 * time.Minute
	// holds is for what almost never changes.
	holds = 15 * time.Minute
)

// Signer checks that requests for kubelet client certificates get approved and signed. It can
// tell only once a node has asked.
func Signer(client kubernetes.Interface) Check {
	return Check{Type: NodeCertificates, Holds: holds, Run: func(ctx context.Context) Result {
		list, err := client.CertificatesV1().CertificateSigningRequests().List(ctx, metav1.ListOptions{ResourceVersion: "0",
			FieldSelector: fields.OneTermEqualSelector("spec.signerName", certv1.KubeAPIServerClientKubeletSignerName).String()})
		if err != nil {
			return unknown("NotRead", err.Error())
		}
		return judge(list.Items, time.Now())
	}}
}

// judge goes by the newest request of a node to be that says something. Those of nodes that are
// there already, core nodes too, are approved by other rules.
func judge(list []certv1.CertificateSigningRequest, now time.Time) Result {
	var last *certv1.CertificateSigningRequest
	for i := range list {
		r := &list[i]
		signed := len(r.Status.Certificate) > 0
		switch {
		case !slices.Contains(r.Spec.Groups, edgev1.BootstrapGroup):
		case !signed && (csr.Has(r, certv1.CertificateDenied) || csr.Has(r, certv1.CertificateFailed) || now.Sub(r.CreationTimestamp.Time) < answerTime):
		case last == nil || r.CreationTimestamp.After(last.CreationTimestamp.Time):
			last = r
		}
	}
	switch {
	case last == nil:
		return unknown("NoneAsked", "no new edge node has asked for a kubelet client certificate lately")
	case len(last.Status.Certificate) > 0:
		return ok("new edge nodes get their kubelet client certificates")
	case csr.Has(last, certv1.CertificateApproved):
		return missing("NoSigner", "edge nodes cannot join: nothing signs kubelet client certificates (request %s is approved, and has none). "+
			"kube-controller-manager needs --cluster-signing-cert-file and --cluster-signing-key-file", last.Name)
	}
	return missing("NotApproved", "edge nodes cannot join: request %s of %s for a kubelet client certificate is not approved. "+
		"Apply deploy/node/bootstrap-rbac.yaml, and see that kube-controller-manager runs its certificate controllers", last.Name, last.Spec.Username)
}

const noPodAccess = "pods on edge nodes cannot use the API as kubernetes.default: "

// PodSigner checks that the certificates which nodes show their pods get signed, by a CA that pods
// trust. It can tell only while there are requests: they are deleted after a while.
func PodSigner(client kubernetes.Interface, signer string, roots *x509.CertPool) Check {
	return Check{Type: PodCertificates, Holds: holds, Run: func(ctx context.Context) Result {
		if roots == nil {
			return unknown("NoCA", "2k8s-hub does not know the cluster's CA")
		}
		// Of all signers: a node may ask another one than the hub expects.
		list, err := client.CertificatesV1().CertificateSigningRequests().List(ctx, metav1.ListOptions{ResourceVersion: "0"})
		if err != nil {
			return unknown("NotRead", err.Error())
		}
		return judgeForPods(list.Items, signer, roots, time.Now())
	}}
}

// judgeForPods goes by the newest certificate that a node got, if it is good: requests without one may
// say something of their node alone. Else it goes by the newest request that is answered or should be.
func judgeForPods(list []certv1.CertificateSigningRequest, signer string, roots *x509.CertPool, now time.Time) Result {
	var signed, without *certv1.CertificateSigningRequest
	for i := range list {
		r := &list[i]
		if _, ok := edgev1.NodeOfUser(r.Spec.Username); !ok {
			continue
		}
		if cr, err := pki.ParseRequest(r.Spec.Request); err != nil || !csr.ForPods(cr) {
			continue
		}
		last := &without
		if len(r.Status.Certificate) > 0 {
			last = &signed
		} else if refusal(r) == "" && now.Sub(r.CreationTimestamp.Time) < answerTime {
			continue
		}
		if *last == nil || r.CreationTimestamp.After((*last).CreationTimestamp.Time) {
			*last = r
		}
	}
	if signed != nil {
		err := trusted(signed.Status.Certificate, roots)
		if err == nil {
			return ok("edge nodes get certificates that their pods trust")
		}
		if without == nil || !without.CreationTimestamp.After(signed.CreationTimestamp.Time) {
			return missing("OtherCA", noPodAccess+"the signer %s signs with a CA that pods do not have in ca.crt, the one in ConfigMap kube-root-ca.crt: %v. "+
				"Set another one with --pod-signer, here and on the nodes", signed.Spec.SignerName, err)
		}
	}
	if without == nil {
		return unknown("NoneAsked", "no edge node has asked for a certificate for its pods lately")
	}
	name, node, asked := without.Name, without.Spec.Username, without.Spec.SignerName
	why := refusal(without)
	switch {
	case why != "":
		return missing("Refused", noPodAccess+"request %s of %s is refused: %s", name, node, why)
	case asked != signer:
		return missing("OtherSigner", noPodAccess+"%s asks the signer %s, but --pod-signer of 2k8s-hub is %s", node, asked, signer)
	case csr.Has(without, certv1.CertificateApproved):
		return missing("NoSigner", noPodAccess+"the signer %s does not sign for them (request %s is approved, and has no certificate). "+
			"Set another one with --pod-signer, here and on the nodes: docs/requirements.md has one for EKS", signer, name)
	}
	return missing("NotApproved", noPodAccess+"request %s of %s is not approved. May 2k8s-hub approve for the signer %s?", name, node, signer)
}

// refusal is why a request will not get a certificate, "" if it may.
func refusal(r *certv1.CertificateSigningRequest) string {
	for _, c := range r.Status.Conditions {
		if c.Type == certv1.CertificateDenied || c.Type == certv1.CertificateFailed {
			return cmp.Or(c.Message, c.Reason, string(c.Type))
		}
	}
	return ""
}

func trusted(chain []byte, roots *x509.CertPool) error {
	certs, err := certutil.ParseCertsPEM(chain)
	if err != nil {
		return err
	}
	return pki.Trusted(roots, certs...)
}

// Authorized checks that the apiserver limits its clients at all: the hub must not be allowed
// what nobody gave it.
func Authorized(client kubernetes.Interface) Check {
	return Check{Type: Authorization, Holds: holds, Run: func(ctx context.Context) Result {
		r, err := client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authzv1.SelfSubjectAccessReview{
			Spec: authzv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authzv1.ResourceAttributes{Verb: "delete", Resource: "namespaces"}}}, metav1.CreateOptions{})
		if err != nil {
			return unknown("NotRead", err.Error())
		}
		if r.Status.Allowed {
			return missing("NotLimited", "a taken-over edge node can do anything in this cluster: kube-apiserver allows 2k8s-hub what no role gives it. "+
				"It needs --authorization-mode=Node,RBAC and the admission plugin NodeRestriction")
		}
		return ok("kube-apiserver limits its clients")
	}}
}
