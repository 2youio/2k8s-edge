package podaccess

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"

	"github.com/2youio/2k8s-edge/internal/kubeapi/satoken"
)

// localKeys makes the issuer's discovery document, by default with the apiserver's address in it,
// name kubernetes.default for the keys: a pod on an edge reaches the apiserver by no other name.
func localKeys(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != satoken.ConfigPath {
			next.ServeHTTP(w, r)
			return
		}
		r = r.Clone(r.Context())
		r.Header.Del("Accept-Encoding")
		a := &answer{header: w.Header(), code: http.StatusOK}
		next.ServeHTTP(a, r)
		body := a.body.Bytes()
		if a.code == http.StatusOK {
			body = withLocalKeys(body)
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.Header().Del("ETag")
		}
		w.WriteHeader(a.code)
		_, _ = w.Write(body)
	})
}

func withLocalKeys(doc []byte) []byte {
	var m map[string]any
	if json.Unmarshal(doc, &m) != nil {
		return doc
	}
	uri, _ := m["jwks_uri"].(string)
	u, err := url.Parse(uri)
	if err != nil || u.Path != satoken.KeysPath {
		return doc
	}
	if _, err := netip.ParseAddr(u.Hostname()); err != nil {
		return doc // a name that someone chose
	}
	u.Host = service + ".default.svc"
	m["jwks_uri"] = u.String()
	out, err := json.Marshal(m)
	if err != nil {
		return doc
	}
	return out
}

// answer holds an answer back.
type answer struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (a *answer) Header() http.Header         { return a.header }
func (a *answer) WriteHeader(code int)        { a.code = code }
func (a *answer) Write(b []byte) (int, error) { return a.body.Write(b) }
