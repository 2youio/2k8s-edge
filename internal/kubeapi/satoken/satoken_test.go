package satoken_test

import (
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/2youio/2k8s-edge/internal/kubeapi/satoken"
	"github.com/2youio/2k8s-edge/internal/kubeapi/satoken/satokentest"
)

const user = "system:serviceaccount:kube-system:a"

func parse(t *testing.T, i *satokentest.Issuer) *satoken.Keys {
	t.Helper()
	k, err := satoken.Parse(i.Config(), i.Keys())
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestVerify(t *testing.T) {
	now := time.Now()
	exp := now.Add(time.Hour)
	issuer, foreign := satokentest.New(t), satokentest.New(t) // both call their key key-0
	old := issuer.Token(user, exp)
	issuer.Rotate()
	keys := parse(t, issuer)
	issuer.Rotate()
	claims := func(change map[string]any) map[string]any {
		c := map[string]any{"iss": satokentest.URL, "sub": user, "aud": satokentest.URL, "exp": exp.Unix(),
			"kubernetes.io": map[string]any{"namespace": "kube-system", "serviceaccount": map[string]any{"name": "a"}}}
		maps.Copy(c, change)
		return c
	}
	second := satokentest.New(t)
	secondKeys := parse(t, second)
	parts := strings.Split(old, ".")
	for _, tc := range []struct {
		name, token string
		keys        *satoken.Keys
		want        string // "" for valid
	}{
		{"valid, of the older key", old, keys, ""},
		{"valid, one audience as a string", second.Sign(claims(nil)), secondKeys, ""},
		{"one of its audiences", second.Token(user, exp, "vault", satokentest.URL), secondKeys, ""},
		{"key newer than the set", issuer.Token(user, exp), keys, "not known"},
		{"same key ID, another key", foreign.Token(user, exp), keys, "error in cryptographic primitive"},
		{"claims replaced", parts[0] + "." + strings.Split(foreign.Token(user, exp.Add(time.Hour)), ".")[1] + "." + parts[2], keys, "error in cryptographic primitive"},
		{"unsigned", "eyJhbGciOiJub25lIn0." + parts[1] + ".", keys, "signature algorithm"},
		{"not a JWT", "abc", keys, "compact JWS"},
		{"expired", second.Token(user, now), secondKeys, "expired"},
		{"no expiry", second.Sign(claims(map[string]any{"exp": 0})), secondKeys, "expired"},
		{"another audience", second.Token(user, exp, "vault"), secondKeys, `for ["vault"]`},
		{"no audience", second.Sign(claims(map[string]any{"aud": []string{}})), secondKeys, "for []"},
		{"another issuer", second.Sign(claims(map[string]any{"iss": "https://other"})), secondKeys, `issuer is "https://other"`},
		{"another user", second.Token("system:serviceaccount:kube-system:b", exp), secondKeys, "another user"},
		{"subject is not the bound one", second.Sign(claims(map[string]any{"kubernetes.io": map[string]any{"namespace": "x"}})), secondKeys, "another user"},
		{"claims of other types", second.Sign(claims(map[string]any{"aud": 1})), secondKeys, "unmarshal"},
	} {
		err := tc.keys.Verify(tc.token, user, []string{satokentest.URL}, now)
		if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
		if errors.Is(err, satoken.ErrUnknownKey) != (tc.want == "not known") {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	for token, want := range map[string]bool{old: true, issuer.Token(user, exp): false} {
		if id, err := satoken.KeyID(token); err != nil || keys.Has(id) != want {
			t.Errorf("key %q: %v", id, err)
		}
	}
	if _, err := satoken.KeyID("abc"); err == nil {
		t.Error("the key of no token")
	}
}

func TestParseRefuses(t *testing.T) {
	i := satokentest.New(t)
	for _, tc := range [][2]string{
		{"", string(i.Keys())}, {string(i.Config()), ""}, {`{}`, string(i.Keys())}, {string(i.Config()), `{"keys":[]}`},
	} {
		if _, err := satoken.Parse([]byte(tc[0]), []byte(tc[1])); err == nil {
			t.Errorf("accepted %q", tc)
		}
	}
}
