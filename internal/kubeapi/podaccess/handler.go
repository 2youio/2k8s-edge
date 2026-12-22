package podaccess

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/yaml"

	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
	"github.com/2youio/2k8s-edge/internal/kubeapi/satoken"
)

const (
	// maxBody is the apiserver's limit of a request's body.
	maxBody = 3 << 20
	// maxWrites is how many bodies are held at a time, maxWritesOfOne those from one address, which
	// all on the host's network share, and bodyTimeout how long one may take: a pod must not use up
	// the node's memory, or the turns of others.
	maxWrites      = 16
	maxWritesOfOne = 4
	bodyTimeout    = 30 * time.Second
)

// keepCA refuses writes of ConfigMaps that hold the node's CA: who reads kube-root-ca.crt as the
// kubelet, or a pod's ca.crt, must not hand that trust to others.
func keepCA(ca string, next http.Handler) http.Handler {
	line := strings.Split(ca, "\n")[1] // no other certificate has the same: it includes the serial number
	held := make(turns, maxWrites)
	var ofOne sync.Map // turns by address
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := r.Method == http.MethodPut || r.Method == http.MethodPost || r.Method == http.MethodPatch
		anonymous := r.Header.Get("Authorization") == "" && (r.TLS == nil || len(r.TLS.VerifiedChains) == 0) // refused by next
		if !write || anonymous || !ofConfigMaps(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		from, _, _ := net.SplitHostPort(r.RemoteAddr)
		own, _ := ofOne.LoadOrStore(from, make(turns, maxWritesOfOne))
		for _, t := range []turns{own.(turns), held} {
			if !t.wait(r.Context()) {
				cache.WriteStatus(w, r, errBusy)
				return
			}
			defer t.done()
		}
		deadline := http.NewResponseController(w).SetReadDeadline
		_ = deadline(time.Now().Add(bodyTimeout))
		data, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
		_ = deadline(time.Time{})
		switch {
		case err != nil:
			err = apierrors.NewBadRequest("reading the body: " + err.Error())
		case len(data) > maxBody:
			err = apierrors.NewRequestEntityTooLargeError(fmt.Sprintf("limit is %d", maxBody))
		case holds(data, r.Header.Get("Content-Type"), line):
			err = apierrors.NewForbidden(configMaps.GroupResource(), "", errors.New("it has the CA of an edge node, which only the pods of that node may trust"))
		}
		if err != nil {
			cache.WriteStatus(w, r, err)
			return
		}
		r = r.Clone(r.Context())
		r.Body = io.NopCloser(bytes.NewReader(data))
		next.ServeHTTP(w, r)
	})
}

// turns has a place for each that may go on at a time.
type turns chan struct{}

func (t turns) wait(ctx context.Context) bool {
	select {
	case t <- struct{}{}:
		return true
	case <-ctx.Done():
	case <-time.After(bodyTimeout):
	}
	return false
}

func (t turns) done() { <-t }

var errBusy = apierrors.NewServiceUnavailable("too many writes of ConfigMaps at a time")

// ofConfigMaps reports whether path names ConfigMaps, or one. Empty segments may be ignored upstream.
func ofConfigMaps(path string) bool {
	p := strings.FieldsFunc(path, func(r rune) bool { return r == '/' })
	if len(p) > 4 && p[2] == "namespaces" {
		p = slices.Delete(p, 2, 4)
	}
	return len(p) > 2 && p[0] == "api" && p[2] == configMaps.Resource
}

// holds reports whether an object or a patch has text in any of its values, also in binaryData.
func holds(body []byte, contentType, text string) bool {
	if bytes.Contains(body, []byte(text)) { // as in protobuf
		return true
	}
	var doc any
	if strings.Contains(contentType, "yaml") {
		return yaml.Unmarshal(body, &doc) == nil && inValues(doc, text)
	}
	return json.Unmarshal(body, &doc) == nil && inValues(doc, text)
}

func inValues(v any, text string) bool {
	in := func(v any) bool { return inValues(v, text) }
	switch v := v.(type) {
	case string:
		data, err := base64.StdEncoding.DecodeString(v)
		return strings.Contains(v, text) || err == nil && bytes.Contains(data, []byte(text))
	case []any:
		return slices.ContainsFunc(v, in)
	case map[string]any:
		return slices.ContainsFunc(slices.Collect(maps.Values(v)), in)
	}
	return false
}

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
