package clustercheck

import (
	"context"
	"fmt"
	"slices"
	"time"

	authzv1 "k8s.io/api/authorization/v1"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/csr"
	"github.com/2youio/2k8s-edge/internal/redirect"
)

// The conditions.
const (
	KubeletAccess    corev1.PodConditionType = "edge.2you.io/KubeletAccess"
	NodeCertificates corev1.PodConditionType = "edge.2you.io/NodeCertificates"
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
