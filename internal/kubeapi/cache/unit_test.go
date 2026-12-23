package cache

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
	bolt "go.etcd.io/bbolt"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
)

func TestParseRequest(t *testing.T) {
	cases := []struct {
		url                      string
		ok                       bool
		verb, res, ns, name, sub string
		group                    string
	}{
		{url: "/api/v1/pods", ok: true, verb: verbList, res: "pods"},
		{url: "/api/v1/namespaces/a/pods?watch=1&resourceVersion=5", ok: true, verb: verbWatch, res: "pods", ns: "a"},
		{url: "/api/v1/namespaces/a/pods/p", ok: true, verb: verbGet, res: "pods", ns: "a", name: "p"},
		{url: "/api/v1/namespaces/a/pods/p/status", ok: true, verb: verbGet, res: "pods", ns: "a", name: "p", sub: "status"},
		{url: "/api/v1/namespaces/a", ok: true, verb: verbGet, res: "namespaces", name: "a"},
		{url: "/api/v1/namespaces/a/status", ok: true, verb: verbGet, res: "namespaces", name: "a", sub: "status"},
		{url: "/api/v1/namespaces", ok: true, verb: verbList, res: "namespaces"},
		{url: "/apis/discovery.k8s.io/v1/endpointslices?labelSelector=a%3Db&limit=500", ok: true, verb: verbList, res: "endpointslices", group: "discovery.k8s.io"},
		{url: "/api/v1/pods?fieldSelector=spec.nodeName%3Dn", ok: true, verb: verbList, res: "pods"},
		{url: "/api/v1/pods?fieldSelector=status.phase%3DRunning"},
		{url: "/api/v1/services?fieldSelector=spec.nodeName%3Dn"},
		{url: "/api/v1/pods?watch=True", ok: true, verb: verbWatch, res: "pods"},
		{url: "/api/v1/pods?watch=1&timeoutSeconds=-1"},
		{url: "/api/v1/pods?continue=abc"},
		{url: "/api/v1/pods?resourceVersionMatch=Exact&resourceVersion=5"},
		{url: "/api/v1/namespaces/a/pods/p/log"},
		{url: "/api/v1/namespaces/a/pods/p/exec"},
		{url: "/api/v1/namespaces/a/pods/p?watch=1"},
		{url: "/api/v1/namespaces/a/pods/p?labelSelector=a"},
		{url: "/api/v1/watch/pods"},
		{url: "/api/v1/namespaces/a/services/s/proxy/x"},
		{url: "/api/v1/pods?sendInitialEvents=true"},
		{url: "/api/v1/pods?watch=1&sendInitialEvents=false"},
		{url: "/api/v1/pods?watch=1&timeoutSeconds=x"},
		{url: "/api/v1/pods?labelSelector=%3D%3D%3D"},
		{url: "/api/v1/pods?resourceVersion=5&resourceVersionMatch=NotOlderThan", ok: true, verb: verbList, res: "pods"},
		{url: "/api/v1/pods?resourceVersionMatch=NotOlderThan"},
		{url: "/api/v1/pods?resourceVersion=5&resourceVersionMatch=Some"},
		{url: "/api/v1/pods?resourceVersion=x"},
		{url: "/api/v1/pods?watch=1&resourceVersion=x"},
		{url: "/api/v1/pods?watch=1&resourceVersionMatch=NotOlderThan"},
		{url: "/api/v1/pods?watch=1&sendInitialEvents=true&resourceVersionMatch=NotOlderThan", ok: true, verb: verbWatch, res: "pods"},
		{url: "/api/v1/pods?watch=1&sendInitialEvents=true"},
		{url: "/api"},
		{url: "/apis/apps/v1"},
		{url: "/version"},
	}
	for _, c := range cases {
		req, ok := parseRequest(httptest.NewRequest("GET", c.url, nil), "")
		if ok != c.ok {
			t.Errorf("%s: ok %v", c.url, ok)
			continue
		}
		if !ok {
			continue
		}
		if req.verb != c.verb || req.gvr.Resource != c.res || req.namespace != c.ns || req.name != c.name || req.subresource != c.sub || req.gvr.Group != c.group {
			t.Errorf("%s: %+v", c.url, req)
		}
	}
	if _, ok := parseRequest(httptest.NewRequest("POST", "/api/v1/pods", nil), ""); ok {
		t.Error("POST is cacheable")
	}
	req, _ := parseRequest(httptest.NewRequest("GET", "/api/v1/pods?watch=true&allowWatchBookmarks=true&timeoutSeconds=7&labelSelector=b%3D1,a%3D2", nil), "")
	if !req.bookmarks || req.timeout != 7*time.Second || req.labels.String() != "a=2,b=1" {
		t.Errorf("params: %+v", req)
	}
}

func TestSelectorKeyAndPath(t *testing.T) {
	a := selector{Version: "v1", Resource: "pods", Labels: "a=1"}
	b := selector{Version: "v1", Resource: "pods", Fields: "a=1"}
	g := selector{Get: true, Group: "apps", Version: "v1", Resource: "deployments", Namespace: "n", Name: "d"}
	if a.key() == b.key() || a.key() == g.key() {
		t.Fatal("keys collide")
	}
	if p := g.path(); p != "/apis/apps/v1/namespaces/n/deployments/d" {
		t.Fatal(p)
	}
	if p := (selector{Get: true, Version: "v1", Resource: "nodes", Name: "x", Subresource: "status"}).path(); p != "/api/v1/nodes/x/status" {
		t.Fatal(p)
	}
	if q := a.query().Encode(); q != "labelSelector=a%3D1" {
		t.Fatal(q)
	}
}

func TestNegotiate(t *testing.T) {
	meta1 := &schema.GroupVersion{Group: "meta.k8s.io", Version: "v1"}
	cases := []struct {
		accept, verb string
		builtin, ok  bool
		media        string
		meta         *schema.GroupVersion
	}{
		{"", verbList, true, true, mediaJSON, nil},
		{"*/*", verbGet, false, true, mediaJSON, nil},
		{storageAccept, verbList, true, true, mediaProto, nil},
		{storageAccept, verbList, false, true, mediaJSON, nil},
		{mediaProto, verbList, false, false, "", nil},
		{"application/yaml", verbGet, true, false, "", nil},
		{"application/json;as=Table;v=v1;g=meta.k8s.io", verbList, true, false, "", nil},
		{"application/json;as=Table;v=v1;g=meta.k8s.io,application/json;as=Table;v=v1beta1;g=meta.k8s.io,application/json", verbList, true, false, "", nil},
		{acceptMetaList, verbList, false, true, mediaJSON, meta1},
		{acceptMetaList, verbGet, true, false, "", nil},
		{"application/vnd.kubernetes.protobuf;as=PartialObjectMetadata;g=meta.k8s.io;v=v1", verbWatch, false, true, mediaProto, meta1},
		{"application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1beta1", verbGet, true, true, mediaJSON, &schema.GroupVersion{Group: "meta.k8s.io", Version: "v1beta1"}},
		{"application/json;as=PartialObjectMetadata;g=other;v=v1", verbGet, true, false, "", nil},
		{"application/json;q=0.5, application/vnd.kubernetes.protobuf", verbGet, true, true, mediaProto, nil},
		{"application/json;q=0, application/vnd.kubernetes.protobuf", verbGet, true, true, mediaProto, nil},
		{"garbage;;", verbGet, true, false, "", nil},
	}
	for _, c := range cases {
		tg, ok := negotiate(c.accept, c.verb, c.builtin)
		if ok != c.ok || tg.mediaType != c.media || (tg.metaGV == nil) != (c.meta == nil) || (c.meta != nil && *tg.metaGV != *c.meta) {
			t.Errorf("%q %s builtin=%v: %+v %v", c.accept, c.verb, c.builtin, tg, ok)
		}
	}
	tg := target{mediaType: mediaProto, metaGV: meta1}
	if ct := tg.watchContentType(); ct != mediaProto+";stream=watch" {
		t.Error(ct)
	}
}

func TestCodecRoundTrips(t *testing.T) {
	p := pod("ns", "p", "n1", map[string]string{"a": "b"})
	p.ResourceVersion = "7"
	data, err := encodeStored(p)
	if err != nil {
		t.Fatal(err)
	}
	if data[0] != protoMagic[0] {
		t.Fatal("built-in not stored as protobuf")
	}
	obj, err := decode(data)
	if err != nil {
		t.Fatal(err)
	}
	if got := obj.(*corev1.Pod); got.Spec.NodeName != "n1" || got.Kind != "Pod" || got.APIVersion != "v1" {
		t.Fatalf("protobuf round trip: %+v", got)
	}
	js, err := encode(p, mediaJSON)
	if err != nil {
		t.Fatal(err)
	}
	if obj, err = decode(js); err != nil || obj.(*corev1.Pod).Labels["a"] != "b" {
		t.Fatalf("JSON round trip: %v", err)
	}
	cr := unstructuredObj("crd.projectcalico.org/v1", "IPPool", "", "pool")
	cr.Object["spec"] = map[string]any{"cidr": "10.0.0.0/8"}
	data, err = encodeStored(cr)
	if err != nil || data[0] != '{' {
		t.Fatalf("custom resource not stored as JSON: %v", err)
	}
	if obj, err = decode(data); err != nil || obj.GetObjectKind().GroupVersionKind().Kind != "IPPool" {
		t.Fatalf("custom resource round trip: %v", err)
	}
	if _, err := encode(cr, mediaProto); err == nil {
		t.Fatal("custom resource encoded as protobuf")
	}
	if _, err := decode([]byte(`{"metadata":{}}`)); err == nil {
		t.Fatal("object without kind decoded")
	}
	if _, err := decode([]byte(`nope`)); err == nil {
		t.Fatal("garbage decoded")
	}
	if _, err := encode(p, "application/yaml-ish"); err == nil {
		t.Fatal("unknown media type encoded")
	}
}

func TestListsAndPartial(t *testing.T) {
	items := []runtime.Object{pod("a", "p1", "n", nil), pod("a", "p2", "n", nil)}
	list, err := newList(schema.GroupVersionKind{Version: "v1", Kind: "PodList"}, items, "9")
	if err != nil {
		t.Fatal(err)
	}
	got, rv, err := listItems(list)
	if err != nil || rv != "9" || len(got) != 2 {
		t.Fatalf("typed list: %v %s %d", err, rv, len(got))
	}
	cr := unstructuredObj("x.io/v1", "Thing", "a", "t")
	ul, err := newList(schema.GroupVersionKind{Group: "x.io", Version: "v1", Kind: "ThingList"}, []runtime.Object{cr}, "3")
	if err != nil {
		t.Fatal(err)
	}
	if got, rv, err = listItems(ul); err != nil || rv != "3" || got[0].GetObjectKind().GroupVersionKind().Kind != "Thing" {
		t.Fatalf("unstructured list: %v", err)
	}
	gv := schema.GroupVersion{Group: "meta.k8s.io", Version: "v1"}
	pl, err := partialList(append(items, cr), "9", gv)
	if err != nil || len(pl.Items) != 3 || pl.Items[2].Name != "t" || pl.Kind != "PartialObjectMetadataList" {
		t.Fatalf("partial list: %v %+v", err, pl)
	}
	if _, err := partial(&metav1.Status{}, gv); err == nil {
		t.Fatal("partial of an object without metadata")
	}
	if b := newObject(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}); b.(*corev1.ConfigMap).Kind != "ConfigMap" {
		t.Fatal("typed bookmark object")
	}
	if fs := fieldSet(pod("a", "p", "node-1", nil)); fs["spec.nodeName"] != "node-1" || fs["metadata.namespace"] != "a" {
		t.Fatalf("field set %v", fs)
	}
	if fs := fieldSet(cr); fs.Has("spec.nodeName") || fs["metadata.name"] != "t" {
		t.Fatalf("field set %v", fs)
	}
}

func stored(t *testing.T, name, rv string) storedObject {
	p := pod("a", name, "n", nil)
	p.ResourceVersion = rv
	o, err := toStored(p)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestStoreReplaceApplyAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	m := selMeta{Selector: selector{Version: "v1", Resource: "pods"}, RV: 10, APIVersion: "v1", Kind: "PodList"}
	key := m.Selector.key()
	r, err := s.replace("id", key, m, []storedObject{stored(t, "a", "1"), stored(t, "b", "2")}, 0, time.Now())
	if err != nil || len(r.changes) != 2 {
		t.Fatalf("first replace: %v %v", err, r.changes)
	}
	m.RV = 20
	r, err = s.replace("id", key, m, []storedObject{stored(t, "b", "3"), stored(t, "c", "4")}, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]watch.EventType{}
	for _, c := range r.changes {
		types[c.Obj.Key] = c.Type
	}
	if types["a/a"] != watch.Deleted || types["a/b"] != watch.Modified || types["a/c"] != watch.Added || len(types) != 3 {
		t.Fatalf("diff %v", types)
	}
	if r, err := s.replace("id", key, m, nil, 0, time.Now()); err != nil || r.changes != nil {
		t.Fatalf("set replaced by one as old: %v", err)
	}
	m.RV = 21
	if err := s.apply("id", key, m, change{Type: watch.Deleted, Obj: stored(t, "c", "21")}); err != nil {
		t.Fatal(err)
	}
	if err := s.apply("id", key, selMeta{Selector: m.Selector, RV: 25, APIVersion: "v1", Kind: "PodList"}); err != nil {
		t.Fatal(err)
	}
	if err := s.putToken("h", tokenRecord{Identity: "x", Expiry: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := s.putToken("old", tokenRecord{Identity: "y", Expiry: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pruneTokens(time.Now()); err != nil {
		t.Fatal(err)
	}
	s.Close()

	if s, err = OpenStore(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.meta("id", key)
	if err != nil || got.RV != 25 || got.gvk().Kind != "PodList" {
		t.Fatalf("meta after reopen: %v %+v", err, got)
	}
	objs, err := s.objects("id", key)
	if err != nil || len(objs) != 1 || objs[0].Key != "a/b" || !bytes.Equal(objs[0].Data, stored(t, "b", "3").Data) {
		t.Fatalf("objects after reopen: %v %+v", err, objs)
	}
	if data, _ := s.object("id", key, "a/c"); data != nil {
		t.Fatal("deleted object found")
	}
	if data, _ := s.object("id", key, "a/b"); !bytes.Equal(data, stored(t, "b", "3").Data) {
		t.Fatal("object a/b")
	}
	if rec, _ := s.token("h"); rec.Identity != "x" {
		t.Fatal("token lost")
	}
	if rec, _ := s.token("old"); rec.Identity != "" {
		t.Fatal("expired token kept")
	}
	if objs, _ := s.objects("other", key); len(objs) != 0 {
		t.Fatal("identities share objects")
	}
	if ms, _ := s.metas("id"); len(ms) != 1 {
		t.Fatalf("metas %v", ms)
	}
	if err := s.drop("id", key); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.meta("id", key); m.stored() {
		t.Fatal("dropped selection found")
	}
	if err := s.drop("nobody", key); err != nil {
		t.Fatal(err)
	}
	if err := s.apply("nobody", key, m); err == nil {
		t.Fatal("bookmark stored without its set")
	}
}

func TestOpenDamagedStore(t *testing.T) {
	page := os.Getpagesize()
	flip := func(data []byte, from int) []byte {
		for i := from; i < len(data); i++ {
			data[i] ^= 0xff
		}
		return data
	}
	for name, tc := range map[string]struct {
		unclean bool
		harm    func(data []byte) []byte
	}{
		"garbage":       {harm: func([]byte) []byte { return bytes.Repeat([]byte("x"), 1<<16) }},
		"no meta pages": {harm: func(data []byte) []byte { return data[:1] }},
		"no more":       {harm: func(data []byte) []byte { return data[:2*page] }},
		"cut off":       {harm: func(data []byte) []byte { return data[:3*page] }},
		"all pages":     {harm: func(data []byte) []byte { return flip(data, 2*page) }},
		// bbolt itself would find this one only once it reads the page.
		"token page": {unclean: true, harm: func(data []byte) []byte {
			return flip(data, bytes.LastIndex(data, []byte("xxxx"))/page*page)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "c.db")
			s, err := OpenStore(path)
			if err != nil {
				t.Fatal(err)
			}
			for i := range 100 {
				if err := s.putToken(strconv.Itoa(i), tokenRecord{Identity: strings.Repeat("x", 500)}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.unclean {
				s.db.Close()
			} else if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			data = tc.harm(data)
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if s, err = OpenStore(path); err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if rec, err := s.token("1"); rec.Identity != "" || err != nil {
				t.Fatalf("not started empty: %v", err)
			}
			if got, err := os.ReadFile(path + ".damaged"); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("damaged file not kept: %v", err)
			}
		})
	}
	if _, err := OpenStore(filepath.Join(t.TempDir(), "missing", "c.db")); err == nil {
		t.Fatal("opened in a missing directory")
	}
}

func TestOpenAfterUncleanStop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.putToken("h", tokenRecord{Identity: "x"}); err != nil {
		t.Fatal(err)
	}
	s.db.Close()
	if s, err = OpenStore(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if rec, err := s.token("h"); rec.Identity == "" || err != nil {
		t.Fatalf("sound file not kept: %v", err)
	}
}

func TestWatchTimeout(t *testing.T) {
	if d := watchTimeout(&request{timeout: time.Second}); d != time.Second {
		t.Fatal(d)
	}
	if d := watchTimeout(&request{}); d < 30*time.Minute || d >= time.Hour {
		t.Fatal(d)
	}
}

func TestTokenIdentity(t *testing.T) {
	exp := time.Now().Add(time.Hour).Unix()
	id, e := tokenIdentity(jwt(map[string]any{"sub": "system:serviceaccount:a:b", "exp": exp}), "h")
	if id != "system:serviceaccount:a:b" || e.Unix() != exp {
		t.Fatal(id, e)
	}
	if id, _ := tokenIdentity(jwt(map[string]any{"iss": "oidc", "sub": "joe"}), "h"); id != "token:h" {
		t.Fatal(id)
	}
	if id, e := tokenIdentity("abcdef.0123456789abcdef", "h"); id != "token:h" || !e.IsZero() {
		t.Fatal(id)
	}
	if id, _ := tokenIdentity("a.!!.c", "h"); id != "token:h" {
		t.Fatal(id)
	}
}

// kubeletCert returns the path of a kubelet certificate file, missing at
// first, and a func writing node's certificate to it, dated age ago.
func kubeletCert(t *testing.T, ca *tunneltest.CA) (path string, rotate func(node string, age time.Duration)) {
	const file = "kubelet-client-current.pem"
	dir := t.TempDir()
	path = filepath.Join(dir, file)
	return path, func(node string, age time.Duration) {
		t.Helper()
		ca.Issue(t, tunneltest.NodeLeaf(node)).WriteBoth(t, dir, file)
		mod := time.Now().Add(-age)
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
}

func TestKubeletNameFollowsRotation(t *testing.T) {
	path, rotate := kubeletCert(t, tunneltest.NewCA(t, "ca"))
	name := CommonName(tunnel.KeyPairLoader(path, path))
	if _, err := name(); err == nil {
		t.Fatal("missing file read")
	}
	for i, node := range []string{"a", "b"} {
		rotate(node, time.Duration(2-i)*time.Minute)
		if cn, err := name(); err != nil || cn != "system:node:"+node {
			t.Fatal(cn, err)
		}
	}
}

func TestKubeletTransportFollowsRotation(t *testing.T) {
	ca := tunneltest.NewCA(t, "ca")
	path, rotate := kubeletCert(t, ca)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.TLS.PeerCertificates[0].Subject.CommonName)
		_ = http.NewResponseController(w).Flush()
		if r.URL.Path == "/watch" {
			<-r.Context().Done()
		}
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: ca.Pool()}
	srv.StartTLS()
	defer srv.Close()
	defer srv.CloseClientConnections()
	base := srv.Client().Transport.(*http.Transport)
	hc := &http.Client{Transport: KubeletTransport(tunnel.KeyPairLoader(path, path), base)}
	if _, err := hc.Get(srv.URL); err == nil {
		t.Fatal("request without a certificate")
	}
	who := func() string {
		t.Helper()
		resp, err := hc.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return string(data)
	}
	rotate("a", 2*time.Minute)
	// A watch keeps the first connection busy.
	resp, err := hc.Get(srv.URL + "/watch")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if cn := who(); cn != "system:node:a" {
		t.Fatal(cn)
	}
	rotate("b", time.Minute)
	if cn := who(); cn != "system:node:b" {
		t.Fatalf("after the rotation: %s", cn)
	}
}

func TestCredentialsLastUsedFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &Cache{cfg: Config{Now: time.Now}, creds: map[Identity][]*client{}}
		soon := time.Now().Add(50 * time.Millisecond)
		for i := range maxCredentials + 5 {
			c.remember(&client{id: "x", token: "t", tokenHash: strconv.Itoa(i)})
		}
		if n := len(c.creds["x"]); n != maxCredentials {
			t.Fatalf("%d credentials kept", n)
		}
		c.remember(&client{id: "x", token: "t", tokenHash: "10"})
		c.remember(&client{id: "x", token: "t", tokenHash: "short", expiry: soon})
		c.remember(&client{id: "y", token: "t", tokenHash: "short", expiry: soon})
		if cl := c.credential("x"); cl.tokenHash != "short" {
			t.Fatal(cl.tokenHash)
		}
		time.Sleep(time.Until(soon))
		if cl := c.credential("x"); cl.tokenHash != "10" {
			t.Fatal(cl.tokenHash)
		}
		c.pruneCredentials(time.Now(), nil)
		if len(c.creds["y"]) != 0 || c.remembered(&client{id: "x", tokenHash: "short"}) != nil || c.credential("y") != nil {
			t.Fatal("expired credential kept")
		}
	})
}

func TestBuiltinResources(t *testing.T) {
	for r, want := range map[schema.GroupVersionResource]bool{
		{Version: "v1", Resource: "endpoints"}:                                   true,
		{Version: "v1", Resource: "pods"}:                                        true,
		{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"}:   true,
		{Group: "networking.k8s.io", Version: "v1", Resource: "networkpolicies"}: true,
		{Group: "networking.k8s.io", Version: "v1", Resource: "ingressclasses"}:  true,
		{Group: "coordination.k8s.io", Version: "v1", Resource: "leases"}:        true,
		{Version: "v1", Resource: "newthings"}:                                   false,
		{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "nodes"}:         false,
	} {
		if builtinResources[r] != want {
			t.Errorf("%v: %v", r, !want)
		}
	}
}

func cm(name, rv string) runtime.Object {
	c := configMap("a", name, nil)
	c.ResourceVersion = rv
	return c
}

// offlineSelection is a selection whose upstream watch only retries.
func offlineSelection(e *env) *selection {
	e.t.Helper()
	e.tun.set(true)
	e.cache.remember(&client{id: "id", token: "t", tokenHash: "h"})
	s, err := e.cache.selection("id", selector{Version: "v1", Resource: "configmaps"})
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

var configMapList = schema.GroupVersionKind{Version: "v1", Kind: "ConfigMapList"}

func TestReplaceHistory(t *testing.T) {
	e := newEnv(t)
	s := offlineSelection(e)
	set := func(rv, base uint64, objs ...runtime.Object) {
		t.Helper()
		if _, err := s.replace(configMapList, objs, rv, base); err != nil {
			t.Fatal(err)
		}
	}
	set(100, 0, cm("x", "50"), cm("gone", "60"), cm("y", "70"))
	// The first fill is no history: older watches must re-list.
	if _, _, err := s.subscribe(5, false, false); !apierrors.IsResourceExpired(err) {
		t.Fatalf("watch from before the first fill: %v", err)
	}
	set(200, 100, cm("x", "200"), cm("y", "150"))
	w, first, err := s.subscribe(100, false, false)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, ev := range first {
		o := ev.obj.(*corev1.ConfigMap)
		got = append(got, string(ev.typ)+" "+o.Name+" "+o.ResourceVersion)
	}
	if want := []string{"DELETED gone 100", "MODIFIED y 150", "MODIFIED x 200"}; !slices.Equal(got, want) {
		t.Fatalf("differences %v, want %v", got, want)
	}
	// An older list is late, or possibly stale, unless it was a consistent read
	// and the set has not moved since: then history went back.
	for _, base := range []uint64{0, 100} {
		set(80, base, cm("z", "80"))
		if m, _ := s.state(); m.RV != 200 {
			t.Fatalf("older list applied: %d", m.RV)
		}
	}
	set(80, 200, cm("z", "80"), cm("x", "200"))
	if m, _ := s.state(); m.RV != 80 {
		t.Fatalf("history not replaced: %d", m.RV)
	}
	if evs := <-w.ch; len(evs) != 1 || evs[0].typ != watch.Error || evs[0].status.Code != http.StatusGone {
		t.Fatalf("local watch goes on: %+v", evs)
	}
	if _, _, err := s.subscribe(79, false, false); !apierrors.IsResourceExpired(err) {
		t.Fatalf("history kept: %v", err)
	}
	if objs, _ := e.store.objects("id", s.key); len(objs) != 2 {
		t.Fatalf("%d objects", len(objs))
	}
}

func TestCoversAndMatches(t *testing.T) {
	everything := func(gvr schema.GroupVersionResource, ns string, f string) *request {
		fs, _ := fields.ParseSelector(f)
		return &request{gvr: gvr, namespace: ns, labels: labels.Everything(), fields: fs}
	}
	pods := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	node := selMeta{Selector: selector{Version: "v1", Resource: "pods", Fields: "spec.nodeName=n1"}}
	all := selMeta{Selector: selector{Version: "v1", Resource: "pods"}}
	nsA := selMeta{Selector: selector{Version: "v1", Resource: "pods", Namespace: "a"}}
	labelled := selMeta{Selector: selector{Version: "v1", Resource: "pods", Labels: "x=y"}}
	if !covers(node, everything(pods, "", "spec.nodeName=n1,metadata.name=p")) || covers(node, everything(pods, "", "")) {
		t.Fatal("node selection")
	}
	if !covers(all, everything(pods, "a", "")) || !covers(nsA, everything(pods, "a", "")) || covers(nsA, everything(pods, "b", "")) {
		t.Fatal("namespace coverage")
	}
	labelledReq := everything(pods, "", "")
	labelledReq.labels, _ = labels.Parse("x=y")
	if covers(labelled, everything(pods, "", "")) || !covers(labelled, labelledReq) || covers(all, everything(schema.GroupVersionResource{Version: "v1", Resource: "services"}, "", "")) {
		t.Fatal("labelled or other resource")
	}
	ls, _ := labels.Parse("app=x")
	fs, _ := fields.ParseSelector("spec.nodeName=n1")
	req := &request{gvr: pods, namespace: "a", labels: ls, fields: fs}
	if !matches(pod("a", "p", "n1", map[string]string{"app": "x"}), req) ||
		matches(pod("b", "p", "n1", map[string]string{"app": "x"}), req) ||
		matches(pod("a", "p", "n2", map[string]string{"app": "x"}), req) ||
		matches(pod("a", "p", "n1", nil), req) {
		t.Fatal("matches")
	}
}

func TestSelectionHistoryAndSlowWatchers(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.History = 3; c.WatcherBuffer = 1 })
	s := offlineSelection(e)
	if _, err := s.replace(configMapList, []runtime.Object{cm("x", "5")}, 10, 0); err != nil {
		t.Fatal(err)
	}
	for i, rv := range []string{"11", "12", "13", "14"} {
		if err := s.apply(watch.Modified, cm("x", rv)); err != nil {
			t.Fatal(i, err)
		}
	}
	if err := s.apply(watch.Modified, cm("x", "12")); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.state(); m.RV != 14 {
		t.Fatalf("stale event applied: %d", m.RV)
	}
	if _, _, err := s.subscribe(10, false, false); err == nil {
		t.Fatal("resumed from before the history")
	}
	if _, _, err := s.subscribe(15, false, false); err == nil {
		t.Fatal("resumed from the future")
	}
	w, first, err := s.subscribe(12, true, false)
	if err != nil || len(first) != 2 {
		t.Fatalf("resume: %v %d", err, len(first))
	}
	// A watcher that does not read is dropped rather than blocking others.
	_ = s.bookmark(20)
	_ = s.apply(watch.Modified, cm("x", "21"))
	if _, ok := <-w.ch; !ok {
		t.Fatal("first event lost")
	}
	if _, ok := <-w.ch; ok {
		t.Fatal("slow watcher kept")
	}
	if err := s.bookmark(19); err != nil {
		t.Fatal(err)
	}
	s.unsubscribe(w)
}

func TestExpiredTokenIsNotRecorded(t *testing.T) {
	e := newEnv(t)
	cl := &client{id: "x", token: "t", tokenHash: "h", expiry: time.Now().Add(-time.Minute)}
	e.cache.accepted(cl)
	if rec, err := e.store.token("h"); rec.Identity != "" || err != nil || cl.standing == accepted {
		t.Fatal("expired token recorded", err)
	}
}

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestStoreCrashesOnDamageInUse(t *testing.T) {
	s := openTestStore(t)
	var got any
	s.crash = func(r any) { got = r }
	_ = s.view(func(*bolt.Tx) error { panic("bad page") })
	if got != "bad page" {
		t.Fatal(got)
	}
	got = nil
	err := s.update(func(tx *bolt.Tx) error { return tx.Bucket(bucketTokens).Put([]byte("h"), []byte("bad")) })
	if err != nil {
		t.Fatal(err)
	}
	if _, _ = s.token("h"); got == nil {
		t.Fatal("undecodable record passed over")
	}
}

// TestCrash runs itself in another process, which must die and leave no file.
func TestCrash(t *testing.T) {
	if path := os.Getenv("CRASH_STORE"); path != "" {
		s, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = recover() }()
		_ = s.view(func(*bolt.Tx) error { panic("bad page") })
		return
	}
	path := filepath.Join(t.TempDir(), "c.db")
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrash$")
	cmd.Env = append(os.Environ(), "CRASH_STORE="+path)
	out, err := cmd.CombinedOutput()
	if err == nil || !bytes.Contains(out, []byte("damaged cache file: bad page")) {
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("file left in place", err)
	}
	if _, err := os.Stat(path + ".damaged"); err != nil {
		t.Fatal(err)
	}
}

func TestApplyNeedsTheStoredSet(t *testing.T) {
	s := openTestStore(t)
	m := selMeta{Selector: selector{Version: "v1", Resource: "pods"}, RV: 10, APIVersion: "v1", Kind: "PodList"}
	if err := s.apply("id", m.Selector.key(), m, change{Type: watch.Added, Obj: stored(t, "a", "10")}); err == nil {
		t.Fatal("event stored without its set")
	}
	if ms, err := s.metas("id"); err != nil || len(ms) != 0 {
		t.Fatal(ms, err)
	}
}

func TestTimedBodyStopsAtTheEnd(t *testing.T) {
	var canceled atomic.Bool
	b := &timedBody{ReadCloser: io.NopCloser(strings.NewReader("x")), patience: 20 * time.Millisecond, cancel: func() {}}
	b.timer = time.AfterFunc(time.Hour, func() { canceled.Store(true) })
	if _, err := io.ReadAll(b); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond) // decoding
	if canceled.Load() {
		t.Fatal("timed out after the last read")
	}
}

func TestRefuseOnlyOwnWatch(t *testing.T) {
	s := offlineSelection(newEnv(t))
	next := false
	s.mu.Lock() // the first prune is about
	s.cancel = func() { next = true }
	s.mu.Unlock()
	old, cancel := context.WithCancel(context.Background())
	cancel()
	s.refuse(old, errHistoryReplaced)
	if next || s.cancel == nil {
		t.Fatal("stopped the next upstream watch")
	}
	s.refuse(context.Background(), errHistoryReplaced)
	if !next || s.cancel != nil {
		t.Fatal("own upstream watch not stopped")
	}
}

func TestObsoleteTypeDroppedAtOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	fill := func(kind string, o storedObject) string {
		t.Helper()
		m := newMeta(selector{Version: "v1", Resource: strings.ToLower(kind)}, schema.GroupVersionKind{Version: "v1", Kind: kind + "List"}, 10)
		if _, err := s.replace("id", m.Selector.key(), m, []storedObject{o}, 0, time.Now()); err != nil {
			t.Fatal(err)
		}
		return m.Selector.key()
	}
	proto := stored(t, "a", "1")
	gone, custom, kept := fill("Gone", proto), fill("Custom", storedObject{Key: "a/a", Data: []byte("{}")}), fill("ConfigMap", proto)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = OpenStore(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for key, want := range map[string]bool{gone: false, custom: true, kept: true} {
		if m, err := s.meta("id", key); err != nil || m.stored() != want {
			t.Errorf("%q stored: %v (%v), want %v", key, m.stored(), err, want)
		}
	}
}

func TestReplaceWithoutItemVersions(t *testing.T) {
	s := openTestStore(t)
	m := newMeta(selector{Version: "v1", Resource: "configmaps"}, configMapList, 10)
	for i, tc := range []struct {
		data    string
		changes int
	}{{"old", 1}, {"new", 1}, {"new", 0}} {
		m.RV++
		r, err := s.replace("id", m.Selector.key(), m, []storedObject{{Key: "a/a", Data: []byte(tc.data)}}, 0, time.Now())
		if err != nil || len(r.changes) != tc.changes {
			t.Fatalf("answer %d: %d changes (%v), want %d", i, len(r.changes), err, tc.changes)
		}
	}
}

func TestHasStatus(t *testing.T) {
	for name, c := range map[string]struct {
		obj  runtime.Object
		want bool
	}{
		"built-in with":    {&corev1.Pod{}, true},
		"built-in without": {&corev1.ConfigMap{}, false},
		"custom":           {&unstructured.Unstructured{Object: map[string]any{"status": map[string]any{}}}, false},
	} {
		if got := hasStatus(c.obj); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
