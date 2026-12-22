package clustercheck

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"time"

	authzv1 "k8s.io/api/authorization/v1"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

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

// NoKubeletAccess is the check of a hub that has no way to the kubelets set.
func NoKubeletAccess() Check {
	return Check{Type: KubeletAccess, Run: func(context.Context) Result {
		return missing("NotConfigured", noAccess+"2k8s-hub has neither --egress-socket nor --virtual-node-cidr")
	}}
}

// Redirect checks that what this host dials in the range of the virtual node addresses arrives
// at this hub.
func Redirect(r netip.Prefix, port uint16) Check {
	return Check{Type: KubeletAccess, Run: func(ctx context.Context) Result {
		addr := netip.AddrPortFrom(redirect.Probe(r), port).String()
		if err := probe(ctx, addr); err != nil {
			return missing("NoRedirect", noAccess+"a connection from this host to %s, in the range of the virtual node addresses, does not arrive at 2k8s-hub: %v. "+
				"See the log of the container redirect; the host also needs a route for the range, such as its default route", addr, err)
		}
		return ok("connections from this host to " + r.String() + " arrive at 2k8s-hub")
	}}
}

func probe(ctx context.Context, addr string) error {
	d := net.Dialer{Deadline: time.Now().Add(3 * time.Second)}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return cause(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(d.Deadline)
	b := make([]byte, len(redirect.Banner))
	if _, err := io.ReadFull(c, b); err != nil {
		return cause(err)
	}
	if string(b) != redirect.Banner {
		return errors.New("something else answers there")
	}
	return nil
}

// cause is err without the addresses, of which the local one is another each time.
func cause(err error) error {
	if op, ok := errors.AsType[*net.OpError](err); ok {
		return op.Err
	}
	return err
}

// Egress checks that this host's kube-apiserver sends its kubelet connections to this hub, by
// node name. local talks to that apiserver; asking it for this Pod's log makes it dial this
// node's kubelet. dialled returns the host of the last such connection, "" if none came yet.
func Egress(local kubernetes.Interface, namespace, pod string, dialled func() string) Check {
	return Check{Type: KubeletAccess, Run: func(ctx context.Context) Result {
		var err error
		// Once it was by name that is not repeated: the apiserver may keep its connection.
		if host := dialled(); host == "" || net.ParseIP(host) != nil {
			_, err = local.CoreV1().Pods(namespace).GetLogs(pod, &corev1.PodLogOptions{TailLines: ptr.To[int64](1)}).DoRaw(ctx)
		}
		host := dialled()
		if host == "" {
			why := ""
			if err != nil {
				why = " (" + err.Error() + ")"
			}
			return missing("NoEgressSelector", noAccess+"the kube-apiserver of this host does not use the socket of 2k8s-hub%s. "+
				"Its --egress-selector-config-file must name the socket", why)
		}
		if net.ParseIP(host) != nil {
			return missing("DialsByAddress", noAccess+"kube-apiserver dials kubelets by address (%s), and those of edge nodes lead nowhere. "+
				"Its --kubelet-preferred-address-types must begin with Hostname", host)
		}
		return ok("kube-apiserver reaches kubelets through 2k8s-hub, by node name")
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
