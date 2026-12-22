// Package satoken checks ServiceAccount tokens against the cluster's public keys, for when
// the apiserver cannot be asked.
package satoken

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// Paths of the apiserver's issuer discovery.
const (
	ConfigPath = "/.well-known/openid-configuration"
	KeysPath   = "/openid/v1/jwks"
)

// Keys is what a cluster's tokens are checked with.
type Keys struct {
	Issuer string             `json:"issuer"`
	Set    jose.JSONWebKeySet `json:"jwks"`
}

// ErrUnknownKey is of a token signed with a key that is not in the set: one made up, or newer
// than the set.
var ErrUnknownKey = errors.New("the token's key is not known")

// algorithms are those the apiserver signs with.
var algorithms = []jose.SignatureAlgorithm{jose.RS256, jose.ES256, jose.ES384, jose.ES512}

// Parse reads the documents at ConfigPath and KeysPath.
func Parse(config, keys []byte) (*Keys, error) {
	var k Keys
	if err := json.Unmarshal(config, &k); err != nil {
		return nil, fmt.Errorf("%s: %w", ConfigPath, err)
	}
	if err := json.Unmarshal(keys, &k.Set); err != nil {
		return nil, fmt.Errorf("%s: %w", KeysPath, err)
	}
	if k.Issuer == "" || len(k.Set.Keys) == 0 {
		return nil, errors.New("no issuer or no keys")
	}
	return &k, nil
}

// KeyID returns the ID of the key that a token says it is signed with.
func KeyID(token string) (string, error) {
	sig, err := jose.ParseSignedCompact(token, algorithms)
	if err != nil {
		return "", err
	}
	return sig.Signatures[0].Header.KeyID, nil
}

// Has reports whether a key of this ID is in the set.
func (k *Keys) Has(id string) bool { return len(k.Set.Key(id)) > 0 }

// Verify returns nil for a token of the ServiceAccount user (system:serviceaccount:<ns>:<name>)
// that is signed by the cluster, for one of the audiences, and not expired. That what the token
// is bound to still exists is not checked, nor its nbf: this clock may be behind.
func (k *Keys) Verify(token, user string, audiences []string, now time.Time) error {
	sig, err := jose.ParseSignedCompact(token, algorithms)
	if err != nil {
		return err
	}
	keys := k.Set.Key(sig.Signatures[0].Header.KeyID)
	if len(keys) == 0 {
		return ErrUnknownKey
	}
	var payload []byte
	for _, key := range keys {
		if payload, err = sig.Verify(key.Key); err == nil {
			break
		}
	}
	if err != nil {
		return err
	}
	var claims struct {
		Issuer     string       `json:"iss"`
		Subject    string       `json:"sub"`
		Audience   jwt.Audience `json:"aud"`
		Expiry     int64        `json:"exp"`
		Kubernetes struct {
			Namespace      string `json:"namespace"`
			ServiceAccount struct {
				Name string `json:"name"`
			} `json:"serviceaccount"`
		} `json:"kubernetes.io"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return err
	}
	switch bound := claims.Kubernetes; {
	case claims.Issuer != k.Issuer:
		return fmt.Errorf("the token's issuer is %q", claims.Issuer)
	case claims.Subject != user || user != "system:serviceaccount:"+bound.Namespace+":"+bound.ServiceAccount.Name:
		return errors.New("the token is of another user")
	case !slices.ContainsFunc(audiences, func(a string) bool { return slices.Contains(claims.Audience, a) }):
		return fmt.Errorf("the token is for %q", []string(claims.Audience))
	case !now.Before(time.Unix(claims.Expiry, 0)):
		return errors.New("the token has expired")
	}
	return nil
}
