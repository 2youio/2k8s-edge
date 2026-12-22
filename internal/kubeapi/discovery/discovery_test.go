package discovery

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
	apidiscoveryv2 "k8s.io/api/apidiscovery/v2"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/disk"
	"k8s.io/client-go/openapi3"
	"k8s.io/client-go/restmapper"

	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
)

const (
	protoAggregated = "application/vnd.kubernetes.protobuf;g=apidiscovery.k8s.io;v=v2;as=APIGroupDiscoveryList"
	acceptProto     = protoAggregated + "," + discovery.AcceptV2 + ",application/json"
	acceptJSON      = discovery.AcceptV2 + ",application/json"
	protoV2         = "application/com.github.proto-openapi.spec.v2@v1.0+protobuf"
	identityA       = "system:serviceaccount:default:a"
	protoV3         = "application/com.github.proto-openapi.spec.v3@v1.0+protobuf"
)

// everything is what `kubectl api-resources` and a RESTMapper see.
func everything(t *testing.T, dc discovery.DiscoveryInterface) map[string][]string {
	t.Helper()
	groups, lists, err := dc.ServerGroupsAndResources()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, g := range groups {
		out["group "+g.Name] = []string{g.PreferredVersion.GroupVersion}
	}
	for _, l := range lists {
		for _, r := range l.APIResources {
			out[l.GroupVersion] = append(out[l.GroupVersion], r.Name+" "+r.Kind)
		}
	}
	v, err := dc.ServerVersion()
	if err != nil {
		t.Fatal(err)
	}
	out["version"] = []string{v.GitVersion}
	mapped, err := restmapper.GetAPIGroupResources(dc)
	if err != nil {
		t.Fatal(err)
	}
	m, err := restmapper.NewDiscoveryRESTMapper(mapped).RESTMapping(schema.GroupKind{Group: "example.com", Kind: "Widget"})
	if err != nil {
		t.Fatal(err)
	}
	out["mapping"] = []string{m.Resource.String()}
	return out
}

func TestClientsOnlineOfflineAndRestarted(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			e := newEnv(t)
			tok := token("a", "1")
			want := everything(t, e.client(tok, legacy))
			if len(want["example.com/v1"]) != 1 || len(want["v1"]) != 1 {
				t.Fatalf("online: %v", want)
			}
			e.cut(true)
			if got := everything(t, e.client(tok, legacy)); !reflect.DeepEqual(got, want) {
				t.Errorf("offline %v, want %v", got, want)
			}
			e.restart()
			if got := everything(t, e.client(tok, legacy)); !reflect.DeepEqual(got, want) {
				t.Errorf("offline after a restart %v, want %v", got, want)
			}
		})
	}
}

// kubectl keeps discovery on disk and asks again with the ETag.
func TestDiskCachedClient(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	cached := func() *disk.CachedDiscoveryClient {
		dc, err := disk.NewCachedDiscoveryClientForConfig(e.config(token("a", "1")), dir+"/discovery", dir+"/http", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		dc.Invalidate()
		return dc
	}
	want := everything(t, cached())
	e.cut(true)
	if got := everything(t, cached()); !reflect.DeepEqual(got, want) {
		t.Errorf("offline %v, want %v", got, want)
	}
}

func TestAggregatedProtobuf(t *testing.T) {
	e := newEnv(t)
	tok := token("a", "1")
	scheme := runtime.NewScheme()
	if err := apidiscoveryv2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"online", "offline"} {
		e.cut(state == "offline")
		resp, body := e.get(tok, apisPath, "Accept", acceptProto)
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/vnd.kubernetes.protobuf") {
			t.Fatalf("%s: %s", state, ct)
		}
		gvk := apidiscoveryv2.SchemeGroupVersion.WithKind("APIGroupDiscoveryList")
		obj, _, err := serializer.NewCodecFactory(scheme).UniversalDeserializer().Decode(body, &gvk, nil)
		if err != nil {
			t.Fatal(err)
		}
		if l, ok := obj.(*apidiscoveryv2.APIGroupDiscoveryList); !ok || len(l.Items) != 3 {
			t.Fatalf("%s: %T %v", state, obj, obj)
		}
	}
}

func TestAnswersAsTheApiserver(t *testing.T) {
	e := newEnv(t)
	tok := token("a", "1")
	check := func() {
		t.Helper()
		for _, p := range []string{versionPath, apiPath, apisPath, "/api/v1", "/apis/example.com/v1"} {
			e.same(tok, p)
			e.same(tok, p, "Accept", "application/json")
		}
		for _, a := range []string{acceptProto, acceptJSON} {
			e.same(tok, apiPath, "Accept", a)
			e.same(tok, apisPath, "Accept", a)
		}
		e.same(tok, openAPIV2, "Accept", protoV2)
		e.same(tok, openAPIV2, "Accept", "application/json", "Accept-Encoding", "identity")
		e.same(tok, openAPIV3)
		e.same(tok, openAPIV3+"/api/v1", "Accept", protoV3)
		e.same(tok, openAPIV3+"/api/v1?hash=0A", "Accept", protoV3) // redirects
	}
	check()
	check() // now with something stored
	e.cut(true)
	e.api.requests()
	check()
	if n := len(e.api.requests()); n != 19 { // same's own
		t.Errorf("%d requests while offline", n)
	}
}

func TestLargeDocument(t *testing.T) {
	e := newEnv(t)
	e.api.v2.UpdateSpec(swagger(strings.Repeat("large ", 100_000)))
	tok := token("a", "1")
	for _, offline := range []bool{false, true} {
		e.cut(offline)
		e.same(tok, openAPIV2, "Accept", "application/json")                                // gzip, by net/http
		e.same(tok, openAPIV2, "Accept", "application/json", "Accept-Encoding", "identity") // not
	}
	d, _, err := e.h.store.get(identityA, openAPIV2, "application/json")
	if err != nil {
		t.Fatal(err)
	}
	if gz, err := e.h.store.body(d.Body); err != nil || d.Size < 600_000 || len(gz) == 0 || len(gz) > 10_000 {
		t.Errorf("%v; %d bytes stored as %d", err, d.Size, len(gz))
	}
}

func TestNotModified(t *testing.T) {
	e := newEnv(t)
	tok := token("a", "1")
	v3 := openAPIV3 + "/apis/example.com/v1"
	hash := strings.Trim(e.expect(http.StatusOK, tok, v3, "Accept", protoV3).Header.Get("ETag"), `"`)
	for path, accept := range map[string]string{apiPath: acceptProto, apisPath: acceptJSON, openAPIV2: protoV2, openAPIV3: "application/json",
		v3 + "?hash=" + hash: protoV3} {
		etag := e.expect(http.StatusOK, tok, path, "Accept", accept).Header.Get("ETag")
		if etag == "" {
			t.Fatalf("%s: no ETag", path)
		}
		e.api.requests()
		for _, offline := range []bool{false, true} {
			e.cut(offline)
			resp := e.expect(http.StatusNotModified, tok, path, "Accept", accept, "If-None-Match", etag)
			if got := resp.Header.Get("ETag"); got != etag {
				t.Errorf("%s, offline %t: ETag %s, want %s", path, offline, got, etag)
			}
			e.expect(http.StatusOK, tok, path, "Accept", accept, "If-None-Match", `"other"`)
		}
		e.cut(false)
		path, _, _ = strings.Cut(path, "?")
		if got := e.api.requests(); !slices.Equal(got, []string{path + " If-None-Match", path + " If-None-Match"}) {
			t.Errorf("%s: asked the apiserver %q", path, got)
		}
	}
}

func TestExplain(t *testing.T) {
	e := newEnv(t)
	dc := e.client(token("a", "1"), false)
	explain := func(gv schema.GroupVersion) (string, error) {
		s, err := openapi3.NewRoot(dc.OpenAPIV3()).GVSpec(gv)
		if err != nil {
			return "", err
		}
		return s.Info.Title, nil
	}
	check := func(state string) {
		t.Helper()
		if title, err := explain(schema.GroupVersion{Version: "v1"}); err != nil || title != "Pod" {
			t.Errorf("%s: %q %v", state, title, err)
		}
		if doc, err := dc.OpenAPISchema(); err != nil || doc.Info == nil {
			t.Errorf("%s: v2: %v %v", state, doc, err)
		}
	}
	check("online")
	e.cut(true)
	check("offline")
	e.cut(false)
	e.api.add("", "v1", "pods", "Pod2")
	e.expect(http.StatusOK, token("a", "1"), openAPIV3, "Accept", "application/json, */*")
	e.cut(true)
	check("offline, with an index newer than the document")
	e.expect(http.StatusServiceUnavailable, token("a", "1"), openAPIV3+"/apis/apps/v1") // never asked for
}

func TestImmutableByHash(t *testing.T) {
	e := newEnv(t)
	tok, path := token("a", "1"), openAPIV3+"/api/v1"
	hash := strings.Trim(e.expect(http.StatusOK, tok, path).Header.Get("ETag"), `"`)
	for _, offline := range []bool{false, true} {
		e.cut(offline)
		h := e.expect(http.StatusOK, tok, path+"?hash="+hash).Header
		if h.Get("Cache-Control") != "public, immutable" || h.Get("Expires") == "" {
			t.Errorf("offline %t: with the hash: %v", offline, h)
		}
		if h := e.expect(http.StatusOK, tok, path).Header; h.Get("Cache-Control") != "no-cache, private" || h.Get("Expires") != "" {
			t.Errorf("offline %t: without the hash: %v", offline, h)
		}
	}
}

func TestOfflineOnlyWhatTheIdentityWasGiven(t *testing.T) {
	e := newEnv(t)
	a, b := token("a", "1"), token("b", "1")
	e.expect(http.StatusOK, a, apisPath)
	e.expect(http.StatusOK, a, versionPath)
	e.expect(http.StatusOK, b, versionPath)
	bodies := 0
	if err := e.h.store.View(func(tx *bolt.Tx) error { bodies = tx.Bucket(bucketBodies).Stats().KeyN; return nil }); err != nil || bodies != 2 {
		t.Errorf("%d bodies stored, %v; two are the same", bodies, err)
	}
	e.cut(true)
	e.expect(http.StatusOK, a, apisPath)
	e.expect(http.StatusServiceUnavailable, b, apisPath)
	e.expect(http.StatusServiceUnavailable, token("a", "forged"), apisPath)
	e.expect(http.StatusUnauthorized, "", apisPath)
	e.expect(http.StatusServiceUnavailable, a, apisPath, "Impersonate-User", "b")

	e.cut(false)
	e.expect(http.StatusUnauthorized, token("a", "bad"), apisPath)
	// A 304 shows the token to be good as well as a 200.
	other := token("a", "2")
	e.api.requests()
	e.expect(http.StatusOK, a, apisPath, "Accept", acceptJSON)
	e.expect(http.StatusOK, other, apisPath, "Accept", acceptJSON)
	if got := e.api.requests(); !slices.Equal(got, []string{apisPath, apisPath + " If-None-Match"}) {
		t.Errorf("asked %q", got)
	}
	e.cut(true)
	e.expect(http.StatusOK, other, apisPath)
}

func TestOfflineUnderAnotherAccept(t *testing.T) {
	e := newEnv(t)
	tok := token("a", "1")
	e.expect(http.StatusOK, tok, apisPath, "Accept", acceptJSON)
	e.expect(http.StatusOK, tok, openAPIV2, "Accept", protoV2)
	e.cut(true)
	e.expect(http.StatusOK, tok, apisPath, "Accept", acceptProto) // its second choice
	e.expect(http.StatusOK, tok, openAPIV2, "Accept", protoV2+",application/json")
	e.expect(http.StatusServiceUnavailable, tok, apisPath, "Accept", "application/json")
}

func TestPassesOtherRequestsThrough(t *testing.T) {
	e := newEnv(t)
	tok := token("a", "1")
	e.expect(http.StatusOK, tok, versionPath)
	e.api.requests()
	for path, code := range map[string]int{versionPath + "?pretty=true": 200, "/metrics": 404, "/livez/ping": 404, "/openid/v1/jwks": 404,
		openAPIV3 + "/../../metrics": 307} {
		e.cut(false)
		e.expect(code, tok, path)
		if n := len(e.api.requests()); n != 1 {
			t.Errorf("%s: %d requests upstream", path, n)
		}
		e.cut(true)
		e.expect(http.StatusServiceUnavailable, tok, path)
	}
	e.expect(http.StatusOK, tok, versionPath+"?timeout=32s")
	e.expect(http.StatusServiceUnavailable, tok, versionPath, "Cache-Control", "no-cache")
	e.cut(false)
	e.expect(http.StatusOK, tok, versionPath, "Cache-Control", "no-cache")
}

func TestErrorsOfTheApiserver(t *testing.T) {
	e := newEnv(t)
	tok := token("a", "1")
	for code, keeps := range map[int]bool{http.StatusInternalServerError: true, http.StatusTooManyRequests: true,
		http.StatusNotFound: false, http.StatusForbidden: false} {
		e.api.set(apisPath, 0)
		e.expect(http.StatusOK, tok, apisPath)
		e.api.set(apisPath, code)
		e.expect(code, tok, apisPath)
		e.cut(true)
		want := http.StatusServiceUnavailable
		if keeps {
			want = http.StatusOK
		}
		e.expect(want, tok, apisPath)
		e.cut(false)
	}
	// OpenAPI v3 answers a failure with an empty 200.
	path := openAPIV3 + "/apis/apps/v1"
	_, want := e.get(tok, path)
	e.api.v3.DeleteGroupVersion("apis/apps/v1")
	if resp, body := e.get(tok, path+"?hash=0A"); resp.StatusCode != http.StatusOK || len(body) > 0 || resp.Header.Get("Expires") != "" {
		t.Errorf("%d %s %v", resp.StatusCode, body, resp.Header)
	}
	e.cut(true)
	if _, body := e.get(tok, path); len(want) == 0 || string(body) != string(want) {
		t.Errorf("offline %q, want %q", body, want)
	}
}

func TestRefreshFindsNewCRDs(t *testing.T) {
	e := newEnv(t)
	a, b := token("a", "1"), token("b", "1")
	everything(t, e.client(a, false))
	everything(t, e.client(b, true))
	e.refresh()
	e.api.requests()
	e.refresh()
	got := e.api.requests()
	slices.Sort(got)
	// One round with nothing new, for both clients: no unaggregated document but /version.
	want := []string{apiPath + " If-None-Match", apiPath + " If-None-Match", apisPath + " If-None-Match", apisPath + " If-None-Match", versionPath}
	if !slices.Equal(got, want) {
		t.Errorf("asked %q, want %q", got, want)
	}

	e.api.add("new.example.com", "v1", "gadgets", "Gadget")
	e.refresh()
	e.cut(true)
	for _, dc := range []*discovery.DiscoveryClient{e.client(a, false), e.client(b, true)} {
		if got := everything(t, dc)["new.example.com/v1"]; !slices.Equal(got, []string{"gadgets Gadget"}) {
			t.Errorf("legacy %t: %v", dc.UseLegacyDiscovery, got)
		}
	}
}

func TestRefreshOpenAPIByHash(t *testing.T) {
	e := newEnv(t)
	tok := token("a", "1")
	for _, p := range []string{openAPIV3, openAPIV3 + "/api/v1", openAPIV3 + "/apis/apps/v1", openAPIV3 + "/apis/batch/v1", openAPIV2} {
		e.expect(http.StatusOK, tok, p)
	}
	e.api.add("", "v1", "pods", "Pod2")
	e.api.v3.DeleteGroupVersion("apis/batch/v1")
	e.api.requests()
	e.refresh()
	want := []string{openAPIV2 + " If-None-Match", openAPIV3 + " If-None-Match", openAPIV3 + "/api/v1 If-None-Match"}
	if got := e.api.requests(); !slices.Equal(got, want) {
		t.Errorf("asked %q, want %q", got, want)
	}
	e.cut(true)
	if _, body := e.get(tok, openAPIV3+"/api/v1"); !strings.Contains(string(body), "Pod2") {
		t.Errorf("offline: %s", body)
	}
	e.expect(http.StatusServiceUnavailable, tok, openAPIV3+"/apis/batch/v1")
}

func TestRefreshSurvivesFailures(t *testing.T) {
	e := newEnv(t)
	a, b := token("a", "1"), token("b", "1")
	everything(t, e.client(a, true))
	e.expect(http.StatusOK, b, versionPath)
	e.refresh()
	e.api.add("new.example.com", "v1", "gadgets", "Gadget")
	e.api.set("/apis/apps/v1", http.StatusServiceUnavailable)
	e.refresh()
	e.api.set("/apis/apps/v1", 0)
	e.api.requests()
	e.refresh() // only what failed
	if got := e.api.requests(); !slices.Contains(got, "/apis/apps/v1") || slices.Contains(got, "/apis/batch/v1") {
		t.Errorf("asked %q", got)
	}

	e.api.set(apiPath, http.StatusTooManyRequests)
	if err := e.h.refresh(t.Context(), e.cache); !errors.Is(err, errBusy) {
		t.Errorf("busy apiserver: %v", err)
	}
	if got := e.api.requests(); !strings.HasPrefix(got[len(got)-1], apiPath+" ") {
		t.Errorf("went on asking a busy apiserver: %q", got)
	}
	e.api.set(apiPath, 0)
	e.cut(true)
	if e.h.refresh(t.Context(), e.cache) == nil {
		t.Error("no error offline")
	}
	e.restart() // no client has come back, so there are no credentials
	e.cut(false)
	e.api.requests()
	e.refresh()
	if got := e.api.requests(); len(got) > 0 {
		t.Errorf("asked %q without credentials", got)
	}
}

func TestRefreshAsksOnceForAll(t *testing.T) {
	e := newEnv(t)
	for _, sa := range []string{"a", "b", "c"} {
		everything(t, e.client(token(sa, "1"), false))
		everything(t, e.client(token(sa, "1"), true))
	}
	e.refresh()
	e.api.add("new.example.com", "v1", "gadgets", "Gadget")
	e.api.requests()
	e.refresh()
	n := map[string]int{}
	for _, r := range e.api.requests() {
		n[r]++
	}
	// Aggregated: b and c are told that a's is theirs too. Unaggregated: only what is new to each.
	if n[apisPath] != 3 || n["/apis/new.example.com/v1"] != 3 || n["/apis/apps/v1"] != 1 || n[versionPath] != 1 {
		t.Errorf("asked %v", n)
	}
	e.cut(true)
	for _, sa := range []string{"a", "b", "c"} {
		if got := everything(t, e.client(token(sa, "1"), false))["new.example.com/v1"]; len(got) != 1 {
			t.Errorf("%s: %v", sa, got)
		}
	}
}

func TestRefreshWithRefusedCredentials(t *testing.T) {
	e := newEnv(t)
	old, good := token("a", "1"), token("a", "2")
	e.expect(http.StatusOK, good, apisPath)
	e.expect(http.StatusOK, old, apisPath) // the one used last
	e.expect(http.StatusOK, old, versionPath)
	e.api.revoke(old)
	e.api.add("new.example.com", "v1", "gadgets", "Gadget")
	e.refresh()
	e.cut(true)
	if _, body := e.get(good, apisPath); !strings.Contains(string(body), "new.example.com") {
		t.Errorf("not refreshed with the other token: %s", body)
	}
	e.cut(false)
	e.api.revoke(good)
	e.refresh()
	e.api.requests()
	e.refresh()
	if got := e.api.requests(); len(got) > 0 {
		t.Errorf("asked %q with refused credentials", got)
	}
}

func TestSlowApiserver(t *testing.T) {
	e := newEnv(t)
	e.timeout = 200 * time.Millisecond
	e.restart()
	tok := token("a", "1")
	e.expect(http.StatusOK, tok, versionPath)
	e.api.mu.Lock()
	e.api.delay = time.Second
	e.api.mu.Unlock()
	e.expect(http.StatusOK, tok, apisPath) // nothing is stored: it waits longer
	began := time.Now()
	e.expect(http.StatusOK, tok, versionPath)
	if d := time.Since(began); d >= time.Second {
		t.Errorf("a stored document took %s", d)
	}
}

// An API server that hangs keeps no other document from being refreshed.
func TestProxiedHang(t *testing.T) {
	e := newEnv(t)
	e.timeout = 50 * time.Millisecond
	e.restart()
	a, b := token("a", "1"), token("b", "1")
	everything(t, e.client(a, true))
	everything(t, e.client(b, true))
	e.api.set("/apis/apps/v1", hang)
	e.api.add("new.example.com", "v1", "gadgets", "Gadget")
	e.api.requests()
	e.refresh()
	n := 0
	for _, r := range e.api.requests() {
		if r == "/apis/apps/v1" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("asked %d times", n)
	}
	e.cut(true)
	for _, tok := range []string{a, b} {
		e.expect(http.StatusOK, tok, "/apis/new.example.com/v1")
		e.expect(http.StatusOK, tok, "/apis/apps/v1")
	}
}

func TestRefreshEndsWhenNothingAnswers(t *testing.T) {
	e := newEnv(t)
	e.timeout = 20 * time.Millisecond
	e.restart()
	for i := range 2 * maxFailed {
		e.api.add(fmt.Sprintf("g%d.example.com", i), "v1", "gadgets", "Gadget")
	}
	everything(t, e.client(token("a", "1"), true))
	for i := range 2 * maxFailed {
		e.api.set(fmt.Sprintf("/apis/g%d.example.com/v1", i), hang)
	}
	e.api.requests()
	if e.h.refresh(t.Context(), e.cache) == nil {
		t.Error("no error")
	}
	n := 0
	for _, r := range e.api.requests() {
		if strings.HasPrefix(r, "/apis/g") {
			n++
		}
	}
	if n != maxFailed+1 {
		t.Errorf("waited %d times", n)
	}
}

func TestDocumentChangesBack(t *testing.T) {
	e := newEnv(t)
	a, b := token("a", "1"), token("b", "1")
	e.expect(http.StatusOK, a, openAPIV2)
	e.api.v2.UpdateSpec(swagger("other"))
	e.expect(http.StatusOK, b, openAPIV2)
	e.api.v2.UpdateSpec(swagger("Widget")) // as the last add did
	want := e.expect(http.StatusOK, a, openAPIV2).Header.Get("ETag")
	if _, newest, err := e.h.store.get(identityA, openAPIV2, ""); err != nil || newest.ETag != want {
		t.Errorf("newest is %s, want %s: %v", newest.ETag, want, err)
	}
}

func TestDamagedBody(t *testing.T) {
	e := newEnv(t)
	tok := token("a", "1")
	e.expect(http.StatusOK, tok, versionPath)
	rec, _, err := e.h.store.get(identityA, versionPath, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.h.store.Update(func(tx *bolt.Tx) error { return tx.Bucket(bucketBodies).Put([]byte(rec.Body), []byte("damaged")) }); err != nil {
		t.Fatal(err)
	}
	e.cut(true)
	e.expect(http.StatusServiceUnavailable, tok, versionPath, "Accept-Encoding", "identity")
}

// Another API server's 401 or 429 is about itself.
func TestProxiedRefusals(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusTooManyRequests} {
		e := newEnv(t)
		a, b := token("a", "1"), token("b", "1")
		everything(t, e.client(a, true))
		e.expect(http.StatusOK, b, versionPath)
		e.api.set("/apis/apps/v1", code)
		e.expect(code, a, "/apis/apps/v1")
		e.api.requests()
		e.refresh()
		if got := e.api.requests(); !slices.Contains(got, "/apis/example.com/v1") {
			t.Errorf("%d ended the refresh: %q", code, got)
		}
		e.cut(true)
		e.expect(http.StatusOK, a, "/apis/apps/v1")
	}
}

func TestEmptyIdentityGoes(t *testing.T) {
	e := newEnv(t)
	tok := token("a", "1")
	e.expect(http.StatusOK, tok, apisPath)
	e.api.set(apisPath, http.StatusForbidden)
	e.expect(http.StatusForbidden, tok, apisPath)
	e.refresh()
	if ids, err := e.h.store.identities(); err != nil || len(ids) > 0 {
		t.Errorf("left: %v %v", ids, err)
	}
}

func TestClockSetBack(t *testing.T) {
	e := newEnv(t)
	a, b := token("a", "1"), token("b", "1")
	e.expect(http.StatusOK, a, openAPIV2)
	rec, _, err := e.h.store.get(identityA, openAPIV2, "")
	if err != nil {
		t.Fatal(err)
	}
	rec.Fetched = time.Now().Add(24 * time.Hour).UnixNano()
	if err := e.h.store.put(identityA, document{record: rec}, time.Now()); err != nil {
		t.Fatal(err)
	}
	e.api.add("new.example.com", "v1", "gadgets", "Gadget")
	want := e.expect(http.StatusOK, b, openAPIV2).Header.Get("ETag")
	if _, newest, err := e.h.store.get(identityA, openAPIV2, ""); err != nil || newest.ETag != want {
		t.Errorf("newest is %s, want %s: %v", newest.ETag, want, err)
	}
}

func TestDamagedErrorAnswer(t *testing.T) {
	resp := &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{"Content-Encoding": {"gzip"}}, Body: io.NopCloser(strings.NewReader("no gzip"))}
	w := httptest.NewRecorder()
	if err := relay(w, resp); err == nil || w.Body.Len() > 0 {
		t.Errorf("%v, wrote %q", err, w.Body)
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write([]byte("sorry"))
	_ = zw.Close()
	resp.Body = io.NopCloser(&buf)
	if err := relay(w, resp); err != nil || w.Code != http.StatusInternalServerError || w.Body.String() != "sorry" || w.Header().Get("Content-Encoding") != "" {
		t.Errorf("%v %d %q %v", err, w.Code, w.Body, w.Header())
	}
}

// run runs the Handler's Run until the test ends or stop.
func (e *env) run() (stop func()) {
	ctx, cancel := context.WithCancel(e.t.Context())
	done := make(chan struct{})
	go func() { e.h.Run(ctx, e.cache); close(done) }()
	return func() { cancel(); <-done }
}

func (e *env) awaitRequest() {
	e.t.Helper()
	for range 500 {
		if len(e.api.requests()) > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatal("no refresh")
}

func TestRunRefreshes(t *testing.T) {
	e := newEnv(t)
	quiet := func(why string) {
		t.Helper()
		time.Sleep(100 * time.Millisecond)
		if got := e.api.requests(); len(got) > 0 {
			t.Errorf("%s: asked %q", why, got)
		}
	}
	prepare := func(cfg Config) (stop func()) {
		t.Helper()
		cfg.Logf = t.Logf
		e.cfg = cfg
		e.restart()
		e.expect(http.StatusOK, token("a", "1"), versionPath)
		e.api.requests()
		return e.run()
	}

	stop := prepare(Config{Interval: 50 * time.Millisecond, Spread: time.Millisecond})
	e.awaitRequest()
	e.awaitRequest()
	stop()

	stop = prepare(Config{Interval: time.Hour, Spread: 10 * time.Millisecond})
	e.awaitRequest()
	quiet("within the interval")
	e.cut(true)
	quiet("tunnel down")
	e.cut(false)
	e.awaitRequest()
	stop()

	stop = prepare(Config{Interval: time.Hour, Spread: 10 * time.Millisecond, Retry: 10 * time.Millisecond})
	e.api.set(versionPath, http.StatusTooManyRequests)
	e.cut(false)
	e.awaitRequest()
	e.awaitRequest()
	stop()
	e.api.set(versionPath, 0)

	stop = prepare(Config{Interval: 1000 * time.Hour, Spread: 1000 * time.Hour})
	e.cut(false)
	quiet("a reconnect's refresh is spread")
	stop()
}

func TestStoreBounds(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	e.cfg.Now, e.cfg.Retention = func() time.Time { return now }, 3*time.Hour
	e.restart()
	pass := func(d time.Duration) {
		t.Helper()
		now = now.Add(d)
		if err := e.h.store.SeenOnline(now); err != nil { // as the cache does
			t.Fatal(err)
		}
	}
	tok, id := token("a", "1"), cache.Identity(identityA)
	for i := range maxVariants + 2 {
		now = now.Add(time.Second)
		e.expect(http.StatusOK, tok, versionPath, "Accept", fmt.Sprintf("application/json, x/%d", i))
	}
	recs, err := e.h.store.records(id, versionPath)
	if err != nil || len(recs) != maxVariants || slices.ContainsFunc(recs, func(r record) bool { return strings.HasSuffix(r.Accept, "/0") }) {
		t.Fatalf("%d variants, %v: %v", len(recs), err, recs)
	}

	e.expect(http.StatusOK, token("b", "1"), apisPath)
	pass(2 * time.Hour)
	e.refresh() // both are still there
	pass(2 * time.Hour)
	e.restart()
	e.get(tok, "/metrics")
	e.refresh() // only a is
	pass(2 * time.Hour)
	e.refresh()
	if ids, err := e.h.store.identities(); err != nil || !slices.Equal(ids, []cache.Identity{id}) {
		t.Errorf("after b's retention: %v %v", ids, err)
	}
	e.restart()
	pass(60 * 24 * time.Hour) // offline
	e.refresh()
	if ids, err := e.h.store.identities(); err != nil || len(ids) != 1 {
		t.Errorf("after 60 days offline: %v %v", ids, err)
	}
	pass(2 * time.Hour)
	e.refresh()
	if ids, err := e.h.store.identities(); err != nil || len(ids) > 0 {
		t.Errorf("identities left: %v %v", ids, err)
	}
	if err := e.h.store.View(func(tx *bolt.Tx) error {
		if n := tx.Bucket(bucketBodies).Stats().KeyN; n > 0 {
			t.Errorf("%d bodies left", n)
		}
		return nil
	}); err != nil {
		t.Error(err)
	}
}

func TestRecordOfAnotherVersion(t *testing.T) {
	e := newEnv(t)
	tok := token("a", "1")
	e.expect(http.StatusOK, tok, versionPath)
	if err := e.h.store.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketRecords).Bucket([]byte(identityA)).Put(record{Path: versionPath}.key(), []byte(`{"size":"big"}`))
	}); err != nil {
		t.Fatal(err)
	}
	e.cut(true)
	e.expect(http.StatusServiceUnavailable, tok, versionPath)
	e.cut(false)
	e.expect(http.StatusOK, tok, versionPath)
	e.cut(true)
	e.expect(http.StatusOK, tok, versionPath)
}

func TestIsDocument(t *testing.T) {
	for p, want := range map[string]bool{"/version": true, "/api": true, "/apis": true, "/api/v1": true, "/apis/apps": true, "/apis/apps/v1": true,
		"/openapi/v2": true, "/openapi/v3": true, "/openapi/v3/apis/apps/v1": true, "/openapi/v3/version": true,
		"/": false, "/apis/": false, "/apis/../metrics": false, "/metrics": false, "/version/x": false, "/apix": false, "/openapi": false, "/api//v1": false, "/healthz": false} {
		if isDocument(p) != want {
			t.Errorf("%s: %t", p, !want)
		}
	}
}

func TestAcceptsGzip(t *testing.T) {
	for v, want := range map[string]bool{"": false, "gzip": true, "br, gzip;q=0.5": true, "gzip; q=0": false, "gzip;q=0.0": false, "deflate": false} {
		if acceptsGzip(http.Header{"Accept-Encoding": {v}}) != want {
			t.Errorf("%q: %t", v, !want)
		}
	}
}
