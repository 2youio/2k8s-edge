package cache

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// Identity is the user the apiserver resolves a client to: a ServiceAccount
// (system:serviceaccount:<ns>:<name>), a node, or an opaque token's hash.
type Identity string

// client is an authenticated local client.
type client struct {
	id Identity
	// known is set when the apiserver has accepted these credentials, so the
	// cache may answer them.
	known bool
	// token is the bearer token; empty for the kubelet's certificate.
	token     string
	tokenHash string
	expiry    time.Time
}

func (c *client) kubelet() bool { return c.token == "" }

var errUnauthenticated = apierrors.NewUnauthorized("no bearer token or kubelet client certificate")

// authenticate resolves a request's client: the kubelet by its verified client
// certificate, anyone else by bearer token.
func (c *Cache) authenticate(r *http.Request) (*client, error) {
	if r.TLS != nil && len(r.TLS.VerifiedChains) > 0 && c.cfg.KubeletName != nil {
		cn := r.TLS.PeerCertificates[0].Subject.CommonName
		if name, err := c.cfg.KubeletName(); err == nil && cn == name {
			return &client{id: Identity(cn), known: true}, nil
		}
	}
	auth, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	token = strings.TrimSpace(token)
	if !strings.EqualFold(auth, "Bearer") || token == "" {
		return nil, errUnauthenticated
	}
	sum := sha256.Sum256([]byte(token))
	cl := &client{token: token, tokenHash: hex.EncodeToString(sum[:])}
	cl.id, cl.expiry = tokenIdentity(token, cl.tokenHash)
	if !cl.expiry.IsZero() && !c.now().Before(cl.expiry) {
		return cl, nil
	}
	rec, found, err := c.cfg.Store.token(cl.tokenHash)
	if err != nil {
		return nil, err
	}
	cl.known = found && rec.Identity == string(cl.id)
	if cl.known {
		c.remember(cl)
	}
	return cl, nil
}

// accepted records that the apiserver accepted cl's token.
func (c *Cache) accepted(cl *client) {
	if cl.known {
		return
	}
	cl.known = true
	if err := c.cfg.Store.putToken(cl.tokenHash, tokenRecord{Identity: string(cl.id), Expiry: cl.expiry}, c.now()); err != nil {
		c.cfg.Logf("cache: recording token of %s: %v", cl.id, err)
	}
	c.remember(cl)
}

// refused forgets a token the apiserver no longer accepts, as a deleted pod's.
func (c *Cache) refused(cl *client) {
	if cl.kubelet() || !cl.known {
		return
	}
	if err := c.cfg.Store.dropToken(cl.tokenHash); err != nil {
		c.cfg.Logf("cache: forgetting token of %s: %v", cl.id, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cur := c.creds[cl.id]; cur != nil && cur.tokenHash == cl.tokenHash {
		delete(c.creds, cl.id)
	}
}

// remember keeps cl's token as its identity's upstream credential.
func (c *Cache) remember(cl *client) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if prev, ok := c.creds[cl.id]; !ok || prev.kubelet() || !cl.expiry.Before(prev.expiry) {
		c.creds[cl.id] = cl
	}
}

// credential returns the latest accepted credential of id.
func (c *Cache) credential(id Identity) *client {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.creds[id]
}

// tokenIdentity reads a JWT's claims without verifying them; they are trusted
// only once the apiserver has accepted the token. Other tokens are their hash.
func tokenIdentity(token, hash string) (Identity, time.Time) {
	opaque := Identity("token:" + hash)
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return opaque, time.Time{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return opaque, time.Time{}
	}
	var claims struct {
		Iss string `json:"iss"`
		Sub string `json:"sub"`
		Exp int64  `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Sub == "" {
		return opaque, time.Time{}
	}
	var exp time.Time
	if claims.Exp > 0 {
		exp = time.Unix(claims.Exp, 0)
	}
	if strings.HasPrefix(claims.Sub, "system:serviceaccount:") {
		return Identity(claims.Sub), exp
	}
	return Identity("jwt:" + claims.Iss + "#" + claims.Sub), exp
}

// CommonName returns the subject of the certificate load returns: with the
// kubelet's, its user (system:node:<name>), for Config.KubeletName.
func CommonName(load func() (*tls.Certificate, error)) func() (string, error) {
	return func() (string, error) {
		cert, err := load()
		if err != nil {
			return "", err
		}
		return cert.Leaf.Subject.CommonName, nil
	}
}
