package hub

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	nodeUserPrefix      = "system:node:"
	nodesGroup          = "system:nodes"
	bootstrapUserPrefix = "system:bootstrap:"
	bootstrappersGroup  = "system:bootstrappers"
)

// Identity is who opened a tunnel.
type Identity struct {
	// Name is the node name, or the bootstrap token's user name.
	Name string
	// Bootstrap tunnels may only reach the apiserver and are not routed to by name.
	Bootstrap bool
}

// kind labels the tunnel in metrics.
func (id Identity) kind() string {
	if id.Bootstrap {
		return "bootstrap"
	}
	return "node"
}

// ErrUnauthenticated is returned for a tunnel without acceptable credentials.
var ErrUnauthenticated = errors.New("unauthenticated")

// Authenticator checks a tunnel request's client certificate or bootstrap token.
type Authenticator struct {
	Client kubernetes.Interface // for TokenReviews
}

// Authenticate returns the identity of r. Its client certificate, if any,
// was already verified against the cluster CA by the TLS handshake.
func (a *Authenticator) Authenticate(ctx context.Context, r *http.Request) (Identity, error) {
	if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
		return nodeFromCert(r.TLS.PeerCertificates[0])
	}
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" {
		return Identity{}, fmt.Errorf("%w: no client certificate or bearer token", ErrUnauthenticated)
	}
	return a.reviewBootstrapToken(ctx, tok)
}

func nodeFromCert(c *x509.Certificate) (Identity, error) {
	name, ok := strings.CutPrefix(c.Subject.CommonName, nodeUserPrefix)
	if !ok || name == "" {
		return Identity{}, fmt.Errorf("%w: certificate subject %q is not a node", ErrUnauthenticated, c.Subject.CommonName)
	}
	if !slices.Contains(c.Subject.Organization, nodesGroup) {
		return Identity{}, fmt.Errorf("%w: certificate of %q not in group %s", ErrUnauthenticated, name, nodesGroup)
	}
	return Identity{Name: name}, nil
}

func (a *Authenticator) reviewBootstrapToken(ctx context.Context, tok string) (Identity, error) {
	tr, err := a.Client.AuthenticationV1().TokenReviews().Create(ctx,
		&authnv1.TokenReview{Spec: authnv1.TokenReviewSpec{Token: tok}}, metav1.CreateOptions{})
	if err != nil {
		return Identity{}, fmt.Errorf("token review: %w", err)
	}
	u := tr.Status.User
	if !tr.Status.Authenticated {
		return Identity{}, fmt.Errorf("%w: token rejected: %s", ErrUnauthenticated, tr.Status.Error)
	}
	if !strings.HasPrefix(u.Username, bootstrapUserPrefix) || !slices.Contains(u.Groups, bootstrappersGroup) {
		return Identity{}, fmt.Errorf("%w: %q is not a bootstrap token", ErrUnauthenticated, u.Username)
	}
	return Identity{Name: u.Username, Bootstrap: true}, nil
}
