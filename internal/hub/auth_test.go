package hub

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"net/http"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func certReq(cn string, orgs ...string) *http.Request {
	r, _ := http.NewRequest(http.MethodGet, "/", nil)
	r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: cn, Organization: orgs}}}}
	return r
}

func tokenReq(tok string) *http.Request {
	r, _ := http.NewRequest(http.MethodGet, "/", nil)
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	return r
}

func TestAuthenticate(t *testing.T) {
	c := fake.NewClientset()
	bootstrapReviews(c)
	a := &Authenticator{Client: c}
	ctx := context.Background()
	cases := []struct {
		name string
		r    *http.Request
		want Identity
		ok   bool
	}{
		{"node cert", certReq("system:node:edge-0001", "system:nodes"), Identity{Name: "edge-0001"}, true},
		{"node cert, no group", certReq("system:node:edge-0001", "other"), Identity{}, false},
		{"empty node name", certReq("system:node:", "system:nodes"), Identity{}, false},
		{"user cert", certReq("alice", "system:nodes"), Identity{}, false},
		{"bootstrap token", tokenReq("good"), Identity{Name: "system:bootstrap:abcdef", Bootstrap: true}, true},
		{"service account token", tokenReq("sa"), Identity{}, false},
		{"bad token", tokenReq("bad"), Identity{}, false},
		{"nothing", tokenReq(""), Identity{}, false},
	}
	for _, tc := range cases {
		id, err := a.Authenticate(ctx, tc.r)
		if tc.ok != (err == nil) || id != tc.want {
			t.Errorf("%s: %+v %v", tc.name, id, err)
		}
		if err != nil && !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("%s: not ErrUnauthenticated: %v", tc.name, err)
		}
	}
	basic := tokenReq("")
	basic.Header.Set("Authorization", "Basic eDp5")
	if _, err := a.Authenticate(ctx, basic); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("basic auth: %v", err)
	}
}

func TestAuthenticateWithoutClient(t *testing.T) {
	if _, err := (&Authenticator{}).Authenticate(context.Background(), tokenReq("good")); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal(err)
	}
}

func TestAuthenticateReviewError(t *testing.T) {
	c := fake.NewClientset()
	c.PrependReactor("create", "tokenreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver down")
	})
	_, err := (&Authenticator{Client: c}).Authenticate(context.Background(), tokenReq("good"))
	if err == nil || errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("review error must not read as unauthenticated: %v", err)
	}
}

func TestReviewErrorIs503(t *testing.T) {
	p := newPKI(t)
	c := fake.NewClientset()
	c.PrependReactor("create", "tokenreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver down")
	})
	a := startHub(t, p, "core-a", hubOpts{client: c})
	_, err := dialEdge(t, p, a, nil, "good")
	if err == nil || !contains(err.Error(), "503") {
		t.Fatalf("got %v", err)
	}
}
