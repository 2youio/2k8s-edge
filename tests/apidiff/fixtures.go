package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"strings"

	authv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	namespace  = "apidiff"
	siteName   = "apidiff"
	fieldOwner = "apidiff"
)

//go:embed fixtures.yaml
var fixtureFile []byte

// apply makes the objects that the cases ask for.
func (c *cluster) apply(ctx context.Context) error {
	docs := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(fixtureFile), 4096)
	for {
		u := &unstructured.Unstructured{}
		if err := docs.Decode(u); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if err := c.objects.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
			return fmt.Errorf("%s %s: %w", u.GetKind(), u.GetName(), err)
		}
	}
}

// tokens are the Authorization headers of the cases' users. Each run has new ones: offline the
// node has not seen them before.
func (c *cluster) tokens(ctx context.Context) (map[string]string, error) {
	out := map[string]string{"nobody": "", "garbage": "Bearer none"}
	for user, req := range map[string]struct {
		account   string
		audiences []string
	}{"": {"reader", nil}, "narrow": {"narrow", nil}, "audience": {"reader", []string{"another"}}} {
		tr := &authv1.TokenRequest{Spec: authv1.TokenRequestSpec{Audiences: req.audiences, ExpirationSeconds: ptr.To[int64](3600)}}
		got, err := c.kube.CoreV1().ServiceAccounts(namespace).CreateToken(ctx, req.account, tr, metav1.CreateOptions{})
		if err != nil {
			return nil, err
		}
		out[user] = "Bearer " + got.Status.Token
	}
	out["forged"] = forged(out[""])
	return out, nil
}

// forged is the token with a signature of the same length that is not its own.
func forged(token string) string {
	i := strings.LastIndex(token, ".") + 1
	return token[:i] + strings.Map(func(r rune) rune {
		if r == 'A' {
			return 'B'
		}
		return 'A'
	}, token[i:])
}
