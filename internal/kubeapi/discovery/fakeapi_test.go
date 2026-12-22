package discovery

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apidiscoveryv2 "k8s.io/api/apidiscovery/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/discovery/aggregated"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/kube-openapi/pkg/handler"
	"k8s.io/kube-openapi/pkg/handler3"
	"k8s.io/kube-openapi/pkg/spec3"
	"k8s.io/kube-openapi/pkg/validation/spec"

	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
)

// fakeAPI serves discovery and OpenAPI with the apiserver's own handlers, except for
// the unaggregated documents.
type fakeAPI struct {
	core, groups aggregated.ResourceManager
	v2           *handler.OpenAPIService
	v3           *handler3.OpenAPIService
	mux          *http.ServeMux

	mu      sync.Mutex
	listed  []metav1.APIGroup
	kinds   map[string]metav1.APIResource // by group version; one each
	answer  map[string]int                // status codes to answer paths with, or hang
	reqs    []*http.Request
	delay   time.Duration
	revoked map[string]bool // Authorization headers
}

// hang is no answer at all.
const hang = -1

func newFakeAPI() *fakeAPI {
	f := &fakeAPI{core: aggregated.NewResourceManager("api"), groups: aggregated.NewResourceManager("apis"),
		v2: handler.NewOpenAPIService(swagger("v1")), v3: handler3.NewOpenAPIService(), mux: http.NewServeMux(),
		kinds: map[string]metav1.APIResource{}, answer: map[string]int{}, revoked: map[string]bool{}}
	f.mux.Handle(apiPath, aggregated.WrapAggregatedDiscoveryToHandler(http.HandlerFunc(f.versions), f.core, nil))
	f.mux.Handle(apisPath, aggregated.WrapAggregatedDiscoveryToHandler(http.HandlerFunc(f.groupList), f.groups, nil))
	f.mux.HandleFunc("/", f.resources)
	f.v2.RegisterOpenAPIVersionedService(openAPIV2, f.mux)
	f.mux.HandleFunc(openAPIV3, f.v3.HandleDiscovery)
	f.mux.HandleFunc(openAPIV3+"/", f.v3.HandleGroupVersion)
	f.add("", "v1", "pods", "Pod")
	f.add("apps", "v1", "deployments", "Deployment")
	f.add("batch", "v1", "jobs", "Job")
	f.add("example.com", "v1", "widgets", "Widget")
	return f
}

func swagger(title string) *spec.Swagger {
	return &spec.Swagger{SwaggerProps: spec.SwaggerProps{Swagger: "2.0", Paths: &spec.Paths{},
		Info: &spec.Info{InfoProps: spec.InfoProps{Title: title, Version: "v1"}}}}
}

// add serves a resource, as when its CRD is installed.
func (f *fakeAPI) add(group, version, resource, kind string) {
	gv := metav1.GroupVersion{Group: group, Version: version}
	mgr, path := f.groups, "apis/"+gv.String()
	if group == "" {
		mgr, path = f.core, "api/"+version
	}
	mgr.AddGroupVersion(group, apidiscoveryv2.APIVersionDiscovery{Version: version, Freshness: apidiscoveryv2.DiscoveryFreshnessCurrent,
		Resources: []apidiscoveryv2.APIResourceDiscovery{{Resource: resource, SingularResource: strings.ToLower(kind), Scope: apidiscoveryv2.ScopeNamespace,
			ResponseKind: &metav1.GroupVersionKind{Group: group, Version: version, Kind: kind}, Verbs: []string{"get", "list"}}}})
	f.v3.UpdateGroupVersion(path, &spec3.OpenAPI{Version: "3.0", Paths: &spec3.Paths{}, Info: &spec.Info{InfoProps: spec.InfoProps{Title: kind, Version: version}}})
	f.v2.UpdateSpec(swagger(kind))
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kinds[gv.String()] = metav1.APIResource{Name: resource, SingularName: strings.ToLower(kind), Kind: kind, Namespaced: true, Verbs: metav1.Verbs{"get", "list"}}
	if group != "" {
		v := metav1.GroupVersionForDiscovery{GroupVersion: gv.String(), Version: version}
		f.listed = append(f.listed, metav1.APIGroup{Name: group, Versions: []metav1.GroupVersionForDiscovery{v}, PreferredVersion: v})
	}
}

func (f *fakeAPI) versions(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, metav1.APIVersions{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "APIVersions"}, Versions: []string{"v1"}})
}

func (f *fakeAPI) groupList(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	writeJSON(w, metav1.APIGroupList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "APIGroupList"}, Groups: f.listed})
}

func (f *fakeAPI) resources(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == versionPath {
		writeJSON(w, map[string]string{"gitVersion": "v1.34.0"})
		return
	}
	gv := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/apis/"), "/api/")
	f.mu.Lock()
	defer f.mu.Unlock()
	res, ok := f.kinds[gv]
	if !ok {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, metav1.APIResourceList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "APIResourceList"}, GroupVersion: gv, APIResources: []metav1.APIResource{res}})
}

func writeJSON(w http.ResponseWriter, obj any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(obj)
}

// ServeHTTP accepts every ServiceAccount token but those that end in "bad".
func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.reqs = append(f.reqs, r)
	tok := r.Header.Get("Authorization")
	code, revoked := f.answer[r.URL.Path], f.revoked[tok]
	delay := f.delay
	f.mu.Unlock()
	time.Sleep(delay)
	if tok == "" || revoked || strings.HasSuffix(tok, "bad") {
		code = http.StatusUnauthorized
	}
	if code == hang {
		<-r.Context().Done()
		return
	}
	if code != 0 {
		http.Error(w, "as told", code)
		return
	}
	w.Header().Set("Cache-Control", "no-cache, private") // as the apiserver's filter
	f.mux.ServeHTTP(w, r)
}

func (f *fakeAPI) revoke(tok string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revoked["Bearer "+tok] = true
}

func (f *fakeAPI) set(path string, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answer[path] = code
}

// requests returns the requests since the last call, as "path[ If-None-Match]".
func (f *fakeAPI) requests() (out []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.reqs {
		s := r.URL.Path
		if r.Header.Get("If-None-Match") != "" {
			s += " If-None-Match"
		}
		out = append(out, s)
	}
	f.reqs = nil
	return out
}

// env is a cache with a Handler in front of a fakeAPI, behind a tunnel to cut.
type env struct {
	t       *testing.T
	api     *fakeAPI
	up      *httptest.Server
	file    string
	cfg     Config
	timeout time.Duration // the cache's UpstreamTimeout
	h       *Handler
	cache   *cache.Cache
	local   *httptest.Server
	stopped func()

	mu      sync.Mutex
	down    bool
	changed chan struct{}
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, api: newFakeAPI(), file: filepath.Join(t.TempDir(), "cache.db"), changed: make(chan struct{}),
		cfg: Config{Interval: time.Hour, Spread: time.Hour, Logf: t.Logf}}
	e.up = httptest.NewServer(e.api)
	t.Cleanup(e.up.Close)
	e.start()
	t.Cleanup(func() { e.stopped() })
	return e
}

func (e *env) start() {
	e.t.Helper()
	st, err := cache.OpenStore(e.file)
	if err != nil {
		e.t.Fatal(err)
	}
	e.cfg.Store, e.cfg.Tunnel = st, e.tunnel
	e.h = New(e.cfg)
	u, _ := url.Parse(e.up.URL)
	e.cache, err = cache.New(cache.Config{Server: u, Transport: http.DefaultTransport, Store: st, NonResource: e.h.Serve, Logf: e.t.Logf, UpstreamTimeout: e.timeout,
		Offline: func() bool { up, _ := e.tunnel(); return !up }})
	if err != nil {
		e.t.Fatal(err)
	}
	e.local = httptest.NewServer(e.cache)
	e.stopped = sync.OnceFunc(func() {
		e.local.CloseClientConnections()
		e.local.Close()
		e.cache.Close()
		st.Close()
	})
}

func (e *env) restart() {
	e.t.Helper()
	e.stopped()
	e.start()
}

func (e *env) tunnel() (bool, <-chan struct{}) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return !e.down, e.changed
}

func (e *env) cut(down bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.down = down
	close(e.changed)
	e.changed = make(chan struct{})
}

func (e *env) refresh() {
	e.t.Helper()
	if err := e.h.refresh(e.t.Context(), e.cache); err != nil {
		e.t.Fatal(err)
	}
}

var expiry = time.Now().Add(time.Hour).Unix()

// token is a token of ServiceAccount default/sa; those of another sig are other tokens.
func token(sa, sig string) string {
	claims := fmt.Sprintf(`{"sub":"system:serviceaccount:default:%s","exp":%d}`, sa, expiry)
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc([]byte(claims)) + "." + sig
}

func (e *env) config(tok string) *rest.Config {
	return &rest.Config{Host: e.local.URL, BearerToken: tok, QPS: -1}
}

func (e *env) client(tok string, legacy bool) *discovery.DiscoveryClient {
	e.t.Helper()
	dc, err := discovery.NewDiscoveryClientForConfig(e.config(tok))
	if err != nil {
		e.t.Fatal(err)
	}
	dc.UseLegacyDiscovery = legacy
	return dc
}

var noRedirects = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// get sends a GET with headers in pairs to base.
func get(t *testing.T, base, tok, path string, header ...string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := noRedirects.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

func (e *env) get(tok, path string, header ...string) (*http.Response, []byte) {
	e.t.Helper()
	return get(e.t, e.local.URL, tok, path, header...)
}

func (e *env) expect(code int, tok, path string, header ...string) *http.Response {
	e.t.Helper()
	resp, body := e.get(tok, path, header...)
	if resp.StatusCode != code {
		e.t.Fatalf("%s: %d, want %d: %s", path, resp.StatusCode, code, body)
	}
	return resp
}

// same checks that the edge answers as the apiserver does.
func (e *env) same(tok, path string, header ...string) {
	e.t.Helper()
	want, wantBody := get(e.t, e.up.URL, tok, path, header...)
	got, body := e.get(tok, path, header...)
	if got.StatusCode != want.StatusCode || !bytes.Equal(body, wantBody) {
		e.t.Errorf("%s: %d %q, want %d %q", path, got.StatusCode, body, want.StatusCode, wantBody)
	}
	for _, k := range []string{"Content-Type", "ETag", "Last-Modified", "Vary", "Cache-Control", "Location"} {
		if g, w := strings.Join(got.Header.Values(k), ", "), strings.Join(want.Header.Values(k), ", "); g != w {
			e.t.Errorf("%s: %s %q, want %q", path, k, g, w)
		}
	}
}
