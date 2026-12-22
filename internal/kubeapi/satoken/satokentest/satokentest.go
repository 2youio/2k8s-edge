// Package satokentest issues ServiceAccount tokens as an apiserver does, for tests.
package satokentest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/2youio/2k8s-edge/internal/kubeapi/satoken"
)

// URL is the issuer, and the apiserver's only audience.
const URL = "https://kubernetes.default.svc"

// Issuer signs tokens with the newest of its keys.
type Issuer struct {
	t    testing.TB
	mu   sync.Mutex
	keys []jose.JSONWebKey // private, newest last
}

// New returns an Issuer with one key.
func New(t testing.TB) *Issuer {
	i := &Issuer{t: t}
	i.Rotate()
	return i
}

// Rotate adds a key and signs with it from now on.
func (i *Issuer) Rotate() {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		i.t.Fatal(err)
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	kid := "key-" + strconv.Itoa(len(i.keys))
	i.keys = append(i.keys, jose.JSONWebKey{Key: key, KeyID: kid, Algorithm: string(jose.ES256), Use: "sig"})
}

// Config is the document at satoken.ConfigPath.
func (i *Issuer) Config() []byte { return i.json(map[string]any{"issuer": URL}) }

// Keys is the document at satoken.KeysPath.
func (i *Issuer) Keys() []byte {
	i.mu.Lock()
	defer i.mu.Unlock()
	var set jose.JSONWebKeySet
	for _, k := range i.keys {
		set.Keys = append(set.Keys, k.Public())
	}
	return i.json(set)
}

// ServeHTTP serves both documents as the apiserver does: in no type that clients ask for.
func (i *Issuer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	doc := map[string]func() []byte{satoken.ConfigPath: i.Config, satoken.KeysPath: i.Keys}[r.URL.Path]
	switch {
	case doc == nil:
		http.NotFound(w, r)
	case r.Header.Get("Accept") != "":
		w.WriteHeader(http.StatusNotAcceptable)
	default:
		_, _ = w.Write(doc())
	}
}

// Token issues a token for the user system:serviceaccount:<ns>:<name>, by default for the apiserver.
func (i *Issuer) Token(user string, exp time.Time, audiences ...string) string {
	if len(audiences) == 0 {
		audiences = []string{URL}
	}
	ns, name, _ := strings.Cut(strings.TrimPrefix(user, "system:serviceaccount:"), ":")
	return i.Sign(map[string]any{"iss": URL, "sub": user, "aud": audiences, "exp": exp.Unix(),
		"kubernetes.io": map[string]any{"namespace": ns, "serviceaccount": map[string]any{"name": name}}})
}

// Sign signs any claims.
func (i *Issuer) Sign(claims map[string]any) string {
	i.mu.Lock()
	key := i.keys[len(i.keys)-1]
	i.mu.Unlock()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, nil)
	if err != nil {
		i.t.Fatal(err)
	}
	token, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		i.t.Fatal(err)
	}
	return token
}

func (i *Issuer) json(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		i.t.Fatal(err)
	}
	return b
}
