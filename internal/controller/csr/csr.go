// Package csr answers the certificate requests of 2k8s-edge nodes, and cleans up after a
// removed node. The kubelets' client certificates are kube-controller-manager's: it approves
// them by RBAC, see deploy/node/bootstrap-rbac.yaml.
package csr

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	csrutil "k8s.io/client-go/util/certificate/csr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/pki"
)

const (
	// addressGrace is how long a Node's addresses may differ from those requested: a kubelet
	// asks for its certificate before it reports them.
	addressGrace = 2 * time.Minute
	minWait      = 2 * time.Second
	maxWait      = time.Minute

	reasonApproved = "EdgeNodeApproved"
	reasonDenied   = "EdgeNodeDenied"
)

// Reconciler approves the serving certificates of the kubelets of 2k8s-edge nodes, and those for
// their pods, which the cluster signs, and approves and signs those of their 2k8s-kube-api.
type Reconciler struct {
	Client client.Client
	// CA returns the one that signs for 2k8s-kube-api, nil while there is none.
	CA func() *pki.CA
	// APIServer returns the apiserver's serving certificate: no node gets one for a name in it.
	APIServer func(ctx context.Context) (*x509.Certificate, error)
	// PodSigner signs the certificates that nodes show their pods as kubernetes.default.
	PodSigner string
	// APIService returns the addresses of the Service default/kubernetes.
	APIService func(ctx context.Context) ([]netip.Addr, error)
}

// denied is why a request is refused for good, waiting why it is not answered yet.
type (
	denied  struct{ error }
	waiting struct{ error }
)

// errNotOurs is a request that is not about a 2k8s-edge node: someone else may approve it.
var errNotOurs = errors.New("not of a 2k8s-edge node")

func deny(format string, args ...any) error { return denied{fmt.Errorf(format, args...)} }

// Reconcile implements reconcile.Reconciler for CertificateSigningRequests.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var csr certv1.CertificateSigningRequest
	if err := r.Client.Get(ctx, req.NamespacedName, &csr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !r.pending(&csr) {
		return ctrl.Result{}, nil
	}
	approved := Has(&csr, certv1.CertificateApproved)
	log := log.FromContext(ctx).WithValues("signer", csr.Spec.SignerName, "requester", csr.Spec.Username)

	cr, err := r.check(ctx, &csr)
	if _, ok := errors.AsType[waiting](err); ok {
		log.Info("certificate request waits", "why", err.Error())
		return ctrl.Result{RequeueAfter: min(max(age(&csr), minWait), maxWait)}, nil
	}
	if errors.Is(err, errNotOurs) {
		log.Info("certificate request left alone", "why", err.Error())
		return ctrl.Result{}, nil
	}
	if _, ok := errors.AsType[denied](err); ok {
		log.Info("certificate request denied", "why", err.Error())
		if approved { // by someone else: it still does not get signed
			setCondition(&csr, certv1.CertificateFailed, reasonDenied, err.Error())
			return ctrl.Result{}, r.Client.Status().Update(ctx, &csr)
		}
		setCondition(&csr, certv1.CertificateDenied, reasonDenied, err.Error())
		return ctrl.Result{}, r.Client.SubResource("approval").Update(ctx, &csr)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if !approved {
		log.Info("certificate request approved")
		setCondition(&csr, certv1.CertificateApproved, reasonApproved, "The request matches the requesting 2k8s-edge node.")
		if err := r.Client.SubResource("approval").Update(ctx, &csr); err != nil {
			return ctrl.Result{}, err
		}
	}
	if csr.Spec.SignerName != edgev1.SignerKubeAPIServing {
		return ctrl.Result{}, nil // the cluster signs it
	}
	return ctrl.Result{}, r.sign(ctx, &csr, cr)
}

// pending reports whether a request is for this controller, and still to be answered.
func (r *Reconciler) pending(csr *certv1.CertificateSigningRequest) bool {
	if len(csr.Status.Certificate) > 0 || Has(csr, certv1.CertificateDenied) || Has(csr, certv1.CertificateFailed) {
		return false
	}
	return csr.Spec.SignerName == edgev1.SignerKubeAPIServing ||
		(csr.Spec.SignerName == certv1.KubeletServingSignerName || csr.Spec.SignerName == r.PodSigner) && !Has(csr, certv1.CertificateApproved)
}

// sign issues the certificate of a 2k8s-kube-api. Only the public key is the requester's.
func (r *Reconciler) sign(ctx context.Context, csr *certv1.CertificateSigningRequest, cr *x509.CertificateRequest) error {
	ca := r.CA()
	if ca == nil {
		return errors.New("no CA to sign with yet")
	}
	ttl := pki.LoopbackTTL
	if s := csr.Spec.ExpirationSeconds; s != nil {
		ttl = min(ttl, csrutil.ExpirationSecondsToDuration(*s))
	}
	leaf := pki.Leaf{CommonName: cr.Subject.CommonName, IPs: cr.IPAddresses}
	cert, err := ca.Issue(leaf, cr.PublicKey, ttl)
	if err != nil {
		return err
	}
	csr.Status.Certificate = pki.EncodeCerts(cert, ca.Cert) // the edge learns the CA from here
	return r.Client.Status().Update(ctx, csr)
}

// check returns the parsed request if its node may have the certificate.
func (r *Reconciler) check(ctx context.Context, csr *certv1.CertificateSigningRequest) (*x509.CertificateRequest, error) {
	name, isNode := edgev1.NodeOfUser(csr.Spec.Username)
	node, err := r.node(ctx, name)
	if err != nil {
		return nil, err
	}
	cr, parseErr := pki.ParseRequest(csr.Spec.Request)
	if parseErr == nil {
		parseErr = cr.CheckSignature()
	}
	forPods := parseErr == nil && ForPods(cr)
	if csr.Spec.SignerName == r.PodSigner && r.PodSigner != certv1.KubeletServingSignerName && !(isNode && forPods) {
		return nil, errNotOurs // others may use the signer
	}
	ours := csr.Spec.SignerName == edgev1.SignerKubeAPIServing
	if !ours && (node == nil || !nodes.IsEdge(node)) {
		if parseErr != nil {
			return nil, errNotOurs
		}
		if err := r.checkOther(ctx, csr, cr, isNode && (node == nil || nodes.IsAnyEdge(node))); err != nil {
			return nil, err
		}
	}
	switch {
	case !isNode || !slices.Contains(csr.Spec.Groups, edgev1.NodesGroup):
		return nil, deny("%q is not a node", csr.Spec.Username)
	case node == nil:
		return nil, waiting{fmt.Errorf("Node %s does not exist yet", name)}
	case !nodes.IsEdge(node) && nodes.IsAnyEdge(node):
		// One that is being converted gets the label a little after its kubelet has started.
		return nil, waiting{fmt.Errorf("node %s is no 2k8s-edge node yet", name)}
	case !nodes.IsEdge(node):
		return nil, deny("node %s is not a 2k8s-edge node", name)
	case parseErr != nil:
		return nil, denied{parseErr}
	case len(cr.EmailAddresses) > 0 || len(cr.URIs) > 0:
		return nil, deny("email and URI names are not allowed")
	}
	if err := checkUsages(csr.Spec.Usages); err != nil {
		return nil, err
	}
	switch {
	case ours:
		return cr, checkKubeAPI(cr, node)
	case forPods:
		return cr, r.checkForPods(ctx, csr, cr)
	}
	return cr, r.checkKubelet(ctx, csr, cr, node)
}

// podName is in every certificate for pods, and in no kubelet's.
var podName = edgev1.APIServiceNames[len(edgev1.APIServiceNames)-1]

// ForPods reports whether a request is for what a node shows its pods as kubernetes.default.
func ForPods(cr *x509.CertificateRequest) bool { return slices.Contains(cr.DNSNames, podName) }

// checkForPods allows exactly the names and addresses of the Service default/kubernetes, and the
// address of 2k8s-kube-api for pods: whoever has the certificate is the apiserver to any pod.
func (r *Reconciler) checkForPods(ctx context.Context, csr *certv1.CertificateSigningRequest, cr *x509.CertificateRequest) error {
	if csr.Spec.SignerName != r.PodSigner {
		return deny("certificates for %s come from the signer %s: set POD_SIGNER on the node", podName, r.PodSigner)
	}
	if err := checkNodeSubject(csr, cr); err != nil {
		return err
	}
	if err := checkPlain(cr); err != nil {
		return err
	}
	apiserver, err := r.APIServer(ctx)
	if err != nil {
		return fmt.Errorf("the apiserver's certificate: %w", err)
	}
	names := sets.New(cr.DNSNames...)
	if missing := sets.New(edgev1.APIServiceNames...).Difference(names); len(missing) > 0 || len(names) != len(cr.DNSNames) {
		return deny("names %q are not those of default/kubernetes", cr.DNSNames)
	}
	switch more := sets.List(names.Delete(edgev1.APIServiceNames...)); {
	case len(more) == 0:
	case len(more) > 1 || !strings.HasPrefix(more[0], podName+"."):
		return deny("names %q are not those of default/kubernetes", more)
	case !slices.Contains(apiserver.DNSNames, more[0]):
		return deny("the apiserver's own certificate does not have the name %s: is the kubelet's clusterDomain right?", more[0])
	}
	service, err := r.APIService(ctx)
	if err != nil {
		return fmt.Errorf("the Service default/kubernetes: %w", err)
	}
	left := sets.New(service...)
	allowed := left.Clone().Insert(netip.MustParseAddr(edgev1.PodAPIAddress))
	for _, raw := range cr.IPAddresses {
		ip, _ := netip.AddrFromSlice(raw)
		if ip = ip.Unmap(); !allowed.Has(ip) {
			return deny("IP %s is not one of default/kubernetes", ip)
		}
		left.Delete(ip)
	}
	if len(left) > 0 {
		return deny("the addresses of default/kubernetes, %v, are not all in it", service)
	}
	return nil
}

// checkPlain refuses whatever else a request holds than the fields that are looked at: a signer may
// copy it. A plain request is the one that Go makes of these fields, but for the key.
func checkPlain(cr *x509.CertificateRequest) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{DNSNames: cr.DNSNames, IPAddresses: cr.IPAddresses,
		Subject: pkix.Name{CommonName: cr.Subject.CommonName, Organization: cr.Subject.Organization}}, key)
	if err != nil {
		return denied{err}
	}
	plain, err := x509.ParseCertificateRequest(der)
	if err != nil {
		return denied{err}
	}
	// What comes after the key are the attributes, with the extensions in them.
	attributes := func(r *x509.CertificateRequest) []byte {
		_, after, _ := bytes.Cut(r.RawTBSCertificateRequest, r.RawSubjectPublicKeyInfo)
		return after
	}
	if !bytes.Equal(cr.RawSubject, plain.RawSubject) || !bytes.Equal(attributes(cr), attributes(plain)) {
		return deny("it holds more than a common name, an organization, DNS names and IPs")
	}
	return nil
}

// checkNodeSubject checks that a request names the node that made it.
func checkNodeSubject(csr *certv1.CertificateSigningRequest, cr *x509.CertificateRequest) error {
	if cr.Subject.CommonName != csr.Spec.Username {
		return deny("common name %q is not the requester, %q", cr.Subject.CommonName, csr.Spec.Username)
	}
	if !slices.Equal(cr.Subject.Organization, []string{edgev1.NodesGroup}) {
		return deny("organization %q is not %s", cr.Subject.Organization, edgev1.NodesGroup)
	}
	return nil
}

// checkOther checks a kubelet's request that is not from a known edge node: it must not be for
// one, and is ours only if it may be from a new node.
func (r *Reconciler) checkOther(ctx context.Context, csr *certv1.CertificateSigningRequest, cr *x509.CertificateRequest, newNode bool) error {
	name, _ := edgev1.NodeOfUser(cr.Subject.CommonName)
	about, err := r.node(ctx, name)
	switch {
	case err != nil:
		return err
	case about != nil && nodes.IsEdge(about):
		return deny("%q may not request a certificate for node %s", csr.Spec.Username, name)
	case !newNode:
		return errNotOurs
	}
	return nil
}

// checkUsages allows what a server's certificate needs, and nothing else.
func checkUsages(usages []certv1.KeyUsage) error {
	got := sets.New(usages...)
	want := sets.New(certv1.UsageDigitalSignature, certv1.UsageServerAuth)
	if !got.Equal(want) && !got.Equal(want.Insert(certv1.UsageKeyEncipherment)) {
		return deny("usages %q are not those of a server", usages)
	}
	return nil
}

func checkKubeAPI(cr *x509.CertificateRequest, node *corev1.Node) error {
	if want := edgev1.KubeAPINamePrefix + node.Name; cr.Subject.CommonName != want || len(cr.Subject.Organization) > 0 {
		return deny("subject %q is not CN=%s", cr.Subject, want)
	}
	if len(cr.DNSNames) > 0 || len(cr.IPAddresses) != 1 || !cr.IPAddresses[0].Equal(pki.Loopback) {
		return deny("names %q %v are not %s alone", cr.DNSNames, cr.IPAddresses, pki.Loopback)
	}
	return nil
}

// checkKubelet checks the names of a certificate that the cluster CA will sign, and which the
// apiserver's clients would trust too. A node writes its Node's addresses itself, so they do
// not suffice to allow one.
func (r *Reconciler) checkKubelet(ctx context.Context, csr *certv1.CertificateSigningRequest, cr *x509.CertificateRequest, node *corev1.Node) error {
	if err := checkNodeSubject(csr, cr); err != nil {
		return err
	}
	if len(cr.DNSNames)+len(cr.IPAddresses) == 0 {
		return deny("no DNS name and no IP")
	}
	apiserver, err := r.APIServer(ctx)
	if err != nil {
		return fmt.Errorf("the apiserver's certificate: %w", err)
	}
	for _, name := range cr.DNSNames {
		if name != node.Name {
			return deny("DNS name %q is not the node's, %s", name, node.Name)
		}
		// The names of Services, and the apiserver's, some of which have no dot.
		if strings.Contains(name, ".") || name == "localhost" || slices.Contains(apiserver.DNSNames, name) {
			return deny("DNS name %q could be another server's: a 2k8s-edge node's name is one label", name)
		}
	}
	service, err := r.APIService(ctx)
	if err != nil {
		return fmt.Errorf("the Service default/kubernetes: %w", err)
	}
	own := addresses(node, corev1.NodeInternalIP)
	var ips []netip.Addr
	for _, raw := range cr.IPAddresses {
		ip, _ := netip.AddrFromSlice(raw)
		ip = ip.Unmap()
		ips = append(ips, ip)
		if ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() {
			return deny("IP %s is not a node's", ip)
		}
		if slices.ContainsFunc(apiserver.IPAddresses, raw.Equal) || slices.Contains(service, ip) {
			return deny("IP %s is the apiserver's", ip)
		}
		if !own.Has(ip) {
			err := fmt.Errorf("IP %s is not among the InternalIPs of Node %s", ip, node.Name)
			if age(csr) < addressGrace {
				return waiting{err}
			}
			return denied{err}
		}
	}
	// Edge sites may repeat addresses among them; a core node's is always another node's.
	var core corev1.NodeList
	if err := r.Client.List(ctx, &core, nodes.NotEdgeSelector, client.UnsafeDisableDeepCopy); err != nil {
		return err
	}
	for i := range core.Items {
		has := addresses(&core.Items[i], corev1.NodeInternalIP, corev1.NodeExternalIP)
		if j := slices.IndexFunc(ips, func(ip netip.Addr) bool { return has.Has(ip) }); j >= 0 {
			return deny("IP %s is that of core node %s", ips[j], core.Items[i].Name)
		}
	}
	return nil
}

func addresses(n *corev1.Node, types ...corev1.NodeAddressType) sets.Set[netip.Addr] {
	out := sets.New[netip.Addr]()
	for _, a := range n.Status.Addresses {
		if ip, err := netip.ParseAddr(a.Address); err == nil && slices.Contains(types, a.Type) {
			out.Insert(ip.Unmap())
		}
	}
	return out
}

// node returns a Node, nil if there is none.
func (r *Reconciler) node(ctx context.Context, name string) (*corev1.Node, error) {
	if name == "" {
		return nil, nil
	}
	var n corev1.Node
	err := r.Client.Get(ctx, client.ObjectKey{Name: name}, &n)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return &n, err
}

func age(csr *certv1.CertificateSigningRequest) time.Duration {
	return time.Since(csr.CreationTimestamp.Time)
}

// Has reports whether a request has a condition.
func Has(csr *certv1.CertificateSigningRequest, t certv1.RequestConditionType) bool {
	return slices.ContainsFunc(csr.Status.Conditions, func(c certv1.CertificateSigningRequestCondition) bool { return c.Type == t })
}

func setCondition(csr *certv1.CertificateSigningRequest, t certv1.RequestConditionType, reason, message string) {
	now := metav1.Now()
	csr.Status.Conditions = append(csr.Status.Conditions, certv1.CertificateSigningRequestCondition{
		Type: t, Status: corev1.ConditionTrue, Reason: reason, Message: message, LastUpdateTime: now, LastTransitionTime: now})
}

// SetupWithManager registers the controller.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).Named("edge-csr").
		For(&certv1.CertificateSigningRequest{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			csr, ok := o.(*certv1.CertificateSigningRequest)
			return ok && r.pending(csr)
		}))).
		WithOptions(controller.Options{MaxConcurrentReconciles: 8}). // many nodes may join at once
		Complete(r)
}
