package cache

import (
	"cmp"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// Identity is the user the apiserver resolves a client to: a ServiceAccount
// (system:serviceaccount:<ns>:<name>), a node, or an opaque token's hash.
type Identity string

// standing is what is known of a client's credentials.
type standing int

const (
	unjudged standing = iota
	vouched           // found good here, offline
	accepted          // by the apiserver, so the cache may answer them
	refused           // by the apiserver
)

// client is an authenticated local client.
type client struct {
	id       Identity
	standing standing
	// token is the bearer token; empty for the kubelet's certificate.
	token     string
	tokenHash string
	expiry    time.Time
}

func (c *client) kubelet() bool { return c.token == "" }

func (c *client) expired(now time.Time) bool { return !c.expiry.IsZero() && !now.Before(c.expiry) }

var errUnauthenticated = apierrors.NewUnauthorized("no bearer token or kubelet client certificate")

// authenticate resolves a request's client: the kubelet by its verified client
// certificate, anyone else by bearer token.
func (c *Cache) authenticate(r *http.Request) (*client, error) {
	if r.TLS != nil && len(r.TLS.VerifiedChains) > 0 && c.cfg.KubeletName != nil {
		cn := r.TLS.PeerCertificates[0].Subject.CommonName
		if name, err := c.cfg.KubeletName(); err == nil && cn == name {
			cl := &client{id: Identity(cn), standing: accepted}
			c.remember(cl)
			return cl, nil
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
	if cl.expired(c.now()) {
		return cl, nil
	}
	if last := c.remembered(cl); last != nil {
		cl.standing = last.standing
	}
	if cl.standing != accepted {
		rec, err := c.cfg.Store.token(cl.tokenHash)
		if err != nil {
			c.cfg.Logf("cache: reading token of %s: %v", cl.id, err)
		}
		switch {
		case rec.Refused:
			cl.standing = refused
		case rec.Identity == string(cl.id):
			cl.standing = accepted
		}
	}
	if cl.standing == accepted || cl.standing == vouched {
		c.remember(cl)
	}
	return cl, nil
}

// accepted records that the apiserver accepted cl's token.
func (c *Cache) accepted(cl *client) {
	if cl.standing == accepted || cl.expired(c.now()) {
		return
	}
	cl.standing = accepted
	c.record(cl)
	c.remember(cl)
	c.noteKey(cl.id, cl.token)
}

// refused forgets credentials the apiserver no longer accepts, as a deleted pod's token, and
// notes those that would be found good offline. One of a key not known here is not among them.
func (c *Cache) refused(cl *client) {
	if c.vouch(cl) != nil {
		return
	}
	c.mu.Lock()
	c.creds[cl.id] = slices.DeleteFunc(c.creds[cl.id], cl.same)
	c.mu.Unlock()
	if cl.kubelet() {
		return
	}
	cl.standing = refused
	c.record(cl)
}

// record stores whether the apiserver has accepted or refused cl's token.
func (c *Cache) record(cl *client) {
	rec := tokenRecord{Identity: string(cl.id), Expiry: cl.expiry, Refused: cl.standing == refused}
	if err := c.cfg.Store.putToken(cl.tokenHash, rec); err != nil {
		c.cfg.Logf("cache: recording token of %s: %v", cl.id, err)
	}
}

func (c *client) same(o *client) bool { return c.tokenHash == o.tokenHash }

// maxCredentials bounds the credentials kept per identity.
const maxCredentials = 16

// remember makes cl its identity's first choice for upstream watches: the
// credential used last is the likeliest to be a live pod's.
func (c *Cache) remember(cl *client) {
	own := *cl // requests change theirs
	c.mu.Lock()
	defer c.mu.Unlock()
	creds := slices.Insert(slices.DeleteFunc(c.creds[cl.id], cl.same), 0, &own)
	c.creds[cl.id] = creds[:min(len(creds), maxCredentials)]
}

// remembered returns what is remembered of cl's credentials, nil if nothing is.
func (c *Cache) remembered(cl *client) *client {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i := slices.IndexFunc(c.creds[cl.id], cl.same); i >= 0 {
		return c.creds[cl.id][i]
	}
	return nil
}

// credential returns the credential of id used last, nil if none is left.
func (c *Cache) credential(id Identity) *client {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, cl := range c.creds[id] {
		if !cl.expired(c.now()) {
			own := *cl
			return &own
		}
	}
	return nil
}

const (
	// opaquePrefix starts the identities that are a single token.
	opaquePrefix         = "token:"
	serviceAccountPrefix = "system:serviceaccount:"
	nodePrefix           = "system:node:"
)

// pruneCredentials forgets expired tokens, and what is kept for the identities
// gone with them.
func (c *Cache) pruneCredentials(now time.Time, gone []Identity) {
	var ended []*selection
	defer func() {
		for _, s := range ended {
			s.end(errSetGone)
		}
	}()
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, creds := range c.creds {
		creds = slices.DeleteFunc(creds, func(cl *client) bool { return cl.expired(now) })
		if c.creds[id] = creds; len(creds) == 0 {
			delete(c.creds, id)
		}
	}
	for k, s := range c.sels {
		if slices.Contains(gone, k.id) {
			ended = append(ended, s)
			delete(c.sels, k)
		}
	}
}

// tokenIdentity reads a ServiceAccount JWT's claims unverified; they are trusted
// only once the apiserver or vouch has accepted the token. Other tokens are their hash:
// what they may read can depend on more than their subject.
func tokenIdentity(token, hash string) (Identity, time.Time) {
	opaque := Identity(opaquePrefix + hash)
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return opaque, time.Time{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return opaque, time.Time{}
	}
	var claims struct {
		Sub string `json:"sub"`
		Exp int64  `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return opaque, time.Time{}
	}
	var exp time.Time
	if claims.Exp > 0 {
		exp = time.Unix(claims.Exp, 0)
	}
	if id := Identity(claims.Sub); id.serviceAccount() {
		return id, exp
	}
	return opaque, exp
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

// KubeletTransport is base presenting the certificate load returns, for
// Config.KubeletTransport. A certificate at another address gets new
// connections: the apiserver checks a connection's on every request.
func KubeletTransport(load func() (*tls.Certificate, error), base *http.Transport) http.RoundTripper {
	return &rotatingTransport{load: load, base: base}
}

type rotatingTransport struct {
	load func() (*tls.Certificate, error)
	base *http.Transport

	mu   sync.Mutex
	cert *tls.Certificate
	cur  *http.Transport
}

func (t *rotatingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rt, err := t.current()
	if err != nil {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, err
	}
	return rt.RoundTrip(r)
}

// CloseIdleConnections is for http.Client's method of that name.
func (t *rotatingTransport) CloseIdleConnections() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cur != nil {
		t.cur.CloseIdleConnections()
	}
}

func (t *rotatingTransport) current() (*http.Transport, error) {
	cert, err := t.load()
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if cert == t.cert {
		return t.cur, nil
	}
	if t.cur != nil {
		t.cur.CloseIdleConnections()
	}
	t.cert, t.cur = cert, t.base.Clone()
	// Connections still busy close by this.
	t.cur.IdleConnTimeout = cmp.Or(t.cur.IdleConnTimeout, 90*time.Second)
	if t.cur.TLSClientConfig == nil {
		t.cur.TLSClientConfig = &tls.Config{}
	}
	t.cur.TLSClientConfig.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		return cert, nil
	}
	return t.cur, nil
}
