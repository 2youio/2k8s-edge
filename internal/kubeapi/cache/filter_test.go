package cache

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"

	"github.com/2youio/2k8s-edge/internal/kubeapi/sitelocal"
)

const (
	slicesPath    = "/apis/discovery.k8s.io/v1/endpointslices"
	endpointsPath = "/api/v1/endpoints"
	optOutLabel   = "service.2you.io/site-local"
	acceptTable   = "application/json;as=Table;v=v1;g=meta.k8s.io"
	// proxySelector is kube-proxy's.
	proxySelector = "!service.kubernetes.io/headless,!service.kubernetes.io/service-proxy-name"
)

const proxyUser = "system:serviceaccount:kube-system:kube-proxy-edge"

// siteEnv is an env with the site-local view of node a1.
type siteEnv struct {
	*env
	site string // at the next start
	tok  string
}

func newSiteEnv(t *testing.T, site string, cfg ...func(*Config)) *siteEnv {
	t.Helper()
	e := &siteEnv{site: site}
	e.env = newEnv(t, append(cfg, func(c *Config) { c.View = viewFrom(e.site) })...)
	e.tok = e.token("kube-system:kube-proxy-edge")
	return e
}

func viewFrom(site string) View {
	return sitelocal.Of(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a1",
		Labels: map[string]string{"topology.2you.io/site": site, "edge.2you.io/site-local": "true"}}})
}

// move takes the node to another site.
func (e *siteEnv) move(site string) { e.cache.SetView(viewFrom(site)) }

// client is a client-go client of the cache asking for one encoding.
func (e *siteEnv) client(mediaType string) *kubernetes.Clientset {
	return e.clientsetOf(e.tok, mediaType, mediaType)
}

// epSlice has an endpoint on each of nodes, whose site is their first letter; "-" on one that
// is not ready.
func epSlice(name string, nodes ...string) *discoveryv1.EndpointSlice {
	s := &discoveryv1.EndpointSlice{
		TypeMeta:    metav1.TypeMeta{APIVersion: "discovery.k8s.io/v1", Kind: "EndpointSlice"},
		ObjectMeta:  metav1.ObjectMeta{Namespace: "apps", Name: name, Labels: map[string]string{discoveryv1.LabelServiceName: name}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Port: ptr.To[int32](80)}},
	}
	for _, n := range nodes {
		n, notReady := strings.CutSuffix(n, "-")
		s.Endpoints = append(s.Endpoints, discoveryv1.Endpoint{Addresses: []string{"ip-" + n}, NodeName: &n, Zone: ptr.To(n[:1]),
			Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(!notReady)}})
	}
	return s
}

func epObject(name string, nodes ...string) *corev1.Endpoints {
	e := &corev1.Endpoints{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Endpoints"}, ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: name}}
	var as []corev1.EndpointAddress
	for _, n := range nodes {
		as = append(as, corev1.EndpointAddress{IP: "ip-" + n, NodeName: &n})
	}
	e.Subsets = []corev1.EndpointSubset{{Addresses: as, Ports: []corev1.EndpointPort{{Port: 80}}}}
	return e
}

// show is an object as "name[node ...]".
func show(obj runtime.Object) string {
	var name string
	nodes := []string{}
	switch o := obj.(type) {
	case *discoveryv1.EndpointSlice:
		name = o.Name
		for _, e := range o.Endpoints {
			nodes = append(nodes, *e.NodeName)
		}
	case *corev1.Endpoints:
		name = o.Name
		for _, s := range o.Subsets {
			for _, a := range s.Addresses {
				nodes = append(nodes, *a.NodeName)
			}
		}
	default:
		return fmt.Sprintf("%T", obj)
	}
	return name + "[" + strings.Join(nodes, " ") + "]"
}

func showSlices(items []discoveryv1.EndpointSlice) string {
	var out []string
	for i := range items {
		out = append(out, show(&items[i]))
	}
	return strings.Join(out, " ")
}

// events are the next n events of w as "TYPE name[node ...]", fewer if they do not come.
func events(t *testing.T, w watch.Interface, n int) []string {
	t.Helper()
	var out []string
	for range n {
		select {
		case ev, ok := <-w.ResultChan():
			if !ok {
				return append(out, "ended")
			}
			out = append(out, string(ev.Type)+" "+show(ev.Object))
		case <-time.After(3 * time.Second):
			return append(out, "nothing more")
		}
	}
	return out
}

func expectEvents(t *testing.T, w watch.Interface, want ...string) {
	t.Helper()
	if got := events(t, w, len(want)); !slices.Equal(got, want) {
		t.Fatalf("events %q, want %q", got, want)
	}
}

func bothEncodings(t *testing.T, fn func(t *testing.T, mediaType string)) {
	for _, mt := range []string{mediaJSON, mediaProto} {
		t.Run(mt, func(t *testing.T) { fn(t, mt) })
	}
}

func TestFilteredReads(t *testing.T) {
	bothEncodings(t, func(t *testing.T, mt string) {
		for _, c := range []struct{ site, slices, endpoints string }{
			{"a", "remote[] web[a1 a2]", "web[a1]"},
			{"", "remote[] web[a1]", "web[a1]"},
			{"b", "remote[b1] web[a1 b1]", "web[a1]"},
		} {
			e := newSiteEnv(t, c.site)
			e.api.put(epSlice("web", "a1", "a2", "b1", "c1"))
			e.api.put(epSlice("remote", "b1"))
			e.api.put(epObject("web", "a1", "a2", "b1"))
			cs := e.client(mt)
			for _, phase := range []string{"online", "offline"} {
				all, err := cs.DiscoveryV1().EndpointSlices("").List(ctx(t), metav1.ListOptions{})
				if err != nil || showSlices(all.Items) != c.slices {
					t.Fatalf("site %q %s: list %v %v", c.site, phase, showSlices(all.Items), err)
				}
				one, err := cs.DiscoveryV1().EndpointSlices("apps").Get(ctx(t), "web", metav1.GetOptions{})
				if err != nil || !strings.HasSuffix(c.slices, show(one)) || len(one.Ports) != 1 {
					t.Fatalf("site %q %s: get %v %v", c.site, phase, one, err)
				}
				eps, err := cs.CoreV1().Endpoints("apps").List(ctx(t), metav1.ListOptions{})
				if err != nil || len(eps.Items) != 1 || show(&eps.Items[0]) != c.endpoints {
					t.Fatalf("site %q %s: endpoints %v %v", c.site, phase, eps, err)
				}
				e.tun.set(true)
			}
			objs, err := e.store.objects(proxyUser,
				selector{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"}.key())
			if err != nil || len(objs) != 2 || !strings.Contains(string(objs[1].Data), "c1") {
				t.Fatalf("not stored as the apiserver sent it: %v %q", err, objs)
			}
		}
	})
}

// TestFilteredInvalidOptions: the apiserver gets them as they are, and refuses them.
func TestFilteredInvalidOptions(t *testing.T) {
	e := newSiteEnv(t, "site-a")
	for _, q := range []string{"resourceVersionMatch=NotOlderThan", "resourceVersion=1&resourceVersionMatch=Some", "limit=x"} {
		e.get(e.tok, slicesPath+"?"+q, mediaJSON)
		e.api.mu.Lock()
		sent := slices.ContainsFunc(e.api.reqs, func(r fakeReq) bool { return r.path == slicesPath && r.query == q })
		e.api.mu.Unlock()
		if !sent {
			t.Errorf("%s has not reached the apiserver", q)
		}
	}
}

func TestFilteredPages(t *testing.T) {
	bothEncodings(t, func(t *testing.T, mt string) {
		e := newSiteEnv(t, "a")
		e.api.put(epSlice("one", "b1"))
		e.api.put(epSlice("three", "b1", "a2"))
		e.api.put(epSlice("two", "a1", "c1"))
		const want = "one[] three[a2] two[a1]"
		client := e.client(mt).DiscoveryV1().EndpointSlices("")
		for what, opts := range map[string]metav1.ListOptions{
			"from the cache": {Limit: 1},
			"passed through": {Limit: 1, ResourceVersion: "103", ResourceVersionMatch: metav1.ResourceVersionMatchExact},
		} {
			var got []string
			pages := 0
			for {
				l, err := client.List(ctx(t), opts)
				if err != nil {
					t.Fatal(err)
				}
				pages++
				got = append(got, showSlices(l.Items))
				if l.Continue == "" {
					break
				}
				opts = metav1.ListOptions{Limit: 1, Continue: l.Continue}
			}
			if s := strings.Join(got, " "); s != want || (what == "passed through") != (pages == 3) {
				t.Errorf("%s: %d pages, %s", what, pages, s)
			}
		}
	})
}

// TestNoUnfilteredReads asks for a remote endpoint in every way that does not go by the cache.
func TestNoUnfilteredReads(t *testing.T) {
	e := newSiteEnv(t, "a")
	e.api.put(epSlice("web", "a1", "b1"))
	e.api.put(epObject("web", "a1", "b1"))
	const metaAccept = "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1"
	impersonate := []string{"Impersonate-User", "someone"}
	for _, c := range []struct {
		name, path, accept string
		header             []string
		contentType        string
	}{
		{"exact", slicesPath + "?resourceVersion=102&resourceVersionMatch=Exact", mediaJSON, nil, mediaJSON},
		{"continue", slicesPath + "?limit=5&continue=0", mediaJSON, nil, mediaJSON},
		{"unknown parameter", slicesPath + "?x=y", mediaProto, nil, mediaProto},
		{"unknown parameter, endpoints", endpointsPath + "?x=y", mediaJSON, nil, mediaJSON},
		{"extra slashes", "/apis/discovery.k8s.io/v1/namespaces/apps/endpointslices/web/?x=y", mediaJSON, nil, mediaJSON},
		{"impersonation", slicesPath, mediaJSON, impersonate, mediaJSON},
		{"impersonation, get", "/api/v1/namespaces/apps/endpoints/web", mediaJSON, impersonate, mediaJSON},
		{"metadata list", slicesPath + "?x=y", acceptMetaList, nil, mediaJSON},
		{"metadata", "/api/v1/namespaces/apps/endpoints/web?x=y", metaAccept, nil, mediaJSON},
		{"kubectl", slicesPath, acceptTable + ",application/json;as=Table;v=v1beta1;g=meta.k8s.io,application/json", nil, mediaJSON},
		{"kubectl passed through", slicesPath + "?x=y", acceptTable + ",application/json", nil, mediaJSON},
		{"no Accept", slicesPath + "?x=y", "", nil, mediaJSON},
	} {
		t.Run(c.name, func(t *testing.T) {
			resp, body := e.do(http.MethodGet, e.tok, c.path, c.accept, nil, c.header...)
			if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "web") || strings.Contains(string(body), "b1") {
				t.Fatalf("%d %s", resp.StatusCode, body)
			}
			if !strings.HasPrefix(c.name, "metadata") && !strings.Contains(string(body), "a1") {
				t.Fatalf("own endpoint missing: %s", body)
			}
			if got := resp.Header.Get("Content-Type"); got != c.contentType {
				t.Fatalf("Content-Type %q", got)
			}
		})
	}
	for path, accept := range map[string]string{
		slicesPath:          acceptTable,
		slicesPath + "?x=y": "application/yaml",
		slicesPath + "?watch=1&x=y&resourceVersion=0": "application/yaml",
	} {
		if resp, body := e.get(e.tok, path, accept); resp.StatusCode != http.StatusNotAcceptable || strings.Contains(string(body), "b1") {
			t.Errorf("%s as %s: %d %s", path, accept, resp.StatusCode, body)
		}
	}
	// Tables of other resources still come from the apiserver.
	if _, body := e.get(e.tok, configMaps, acceptTable); !strings.Contains(string(body), "Table") {
		t.Errorf("table: %s", body)
	}
	// So do errors, in the client's encoding.
	resp, body := e.get(e.tok, "/api/v1/namespaces/apps/endpoints/none?x=y", mediaJSON)
	var st metav1.Status
	if err := json.Unmarshal(body, &st); err != nil || resp.StatusCode != http.StatusNotFound || st.Reason != metav1.StatusReasonNotFound {
		t.Errorf("error: %d %s", resp.StatusCode, body)
	}
}

func TestPassedThroughAnswerNotUnderstood(t *testing.T) {
	e := newSiteEnv(t, "a", func(c *Config) {
		c.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			resp := answer(r, http.StatusOK, http.NoBody)
			if strings.Contains(r.URL.RawQuery, "busy") {
				resp.StatusCode, resp.Header = http.StatusTooManyRequests, http.Header{"Content-Type": {"text/plain"}}
			}
			return resp, nil
		})
	})
	if resp, _ := e.get(e.tok, slicesPath+"?x=y", mediaJSON); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("an answer that cannot be filtered: %d", resp.StatusCode)
	}
	if resp, _ := e.get(e.tok, slicesPath+"?x=busy", mediaJSON); resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("an error in plain text: %d", resp.StatusCode)
	}
}

func TestReadResource(t *testing.T) {
	for path, want := range map[string]string{
		"/api/v1/endpoints":                      "endpoints",
		"/api/v1/namespaces/n/endpoints/x":       "endpoints",
		"/api/v1/watch/endpoints":                "endpoints",
		"/api/v1/watch/namespaces/n/endpoints/x": "endpoints",
		"//api/v1/namespaces/n/endpoints//":      "endpoints",
		"/api/v1/namespaces//endpoints":          "endpoints",
		"/api/v1/watch/namespaces//endpoints":    "endpoints",
		"/api/v1/./endpoints":                    ".",
		slicesPath:                               "endpointslices",
		"/apis/discovery.k8s.io/v1/watch":        "",
		"/api/v1/namespaces/endpoints":           "namespaces",
		"/api/v1":                                "",
		"/apis/discovery.k8s.io/v1":              "",
		"/version":                               "",
	} {
		r, _ := http.NewRequest(http.MethodGet, "http://x"+path, nil)
		if gvr, _ := readResource(r); gvr.Resource != want {
			t.Errorf("%s: %q, want %q", path, gvr.Resource, want)
		}
	}
	r, _ := http.NewRequest(http.MethodPut, "http://x/api/v1/endpoints", nil)
	if _, ok := readResource(r); ok {
		t.Error("a write is no read")
	}
}

func TestFilteredWatch(t *testing.T) {
	bothEncodings(t, func(t *testing.T, mt string) {
		e := newSiteEnv(t, "a")
		e.api.put(epSlice("web", "a1", "b1"))
		client := e.client(mt).DiscoveryV1().EndpointSlices("")
		w, err := client.Watch(ctx(t), metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Stop()
		expectEvents(t, w, "ADDED web[a1]")
		e.waitWatches(1)

		// A remote endpoint's changes are none here, whatever else a write touches.
		notReady := epSlice("web", "a1", "b1-")
		notReady.Annotations = map[string]string{corev1.EndpointsLastChangeTriggerTime: "now"}
		e.api.put(notReady)
		e.api.put(epSlice("web", "a1", "b1", "b2"))
		e.api.put(epSlice("web", "a1", "a2", "b1"))
		expectEvents(t, w, "MODIFIED web[a1 a2]")
		e.api.put(epSlice("web", "a1-", "a2", "b1"))
		expectEvents(t, w, "MODIFIED web[a1 a2]")
		e.api.put(epSlice("web", "b1"))
		expectEvents(t, w, "MODIFIED web[]") // not DELETED
		e.api.put(epSlice("remote", "b1"))
		expectEvents(t, w, "ADDED remote[]")
		e.api.remove(epSlice("web"))
		expectEvents(t, w, "DELETED web[]")

		// The opt-out comes and goes with the Service's label.
		open := epSlice("remote", "b1")
		open.Labels[optOutLabel] = "false"
		e.api.put(open)
		expectEvents(t, w, "MODIFIED remote[b1]")
		e.api.put(epSlice("remote", "b1"))
		expectEvents(t, w, "MODIFIED remote[]")
	})
}

func TestFilteredWatchOfEndpoints(t *testing.T) {
	bothEncodings(t, func(t *testing.T, mt string) {
		e := newSiteEnv(t, "a")
		w, err := e.client(mt).CoreV1().Endpoints("").Watch(ctx(t), metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Stop()
		e.waitWatches(1)
		e.api.put(epObject("web", "a1", "b1"))
		e.api.put(epObject("web", "a1", "b2"))
		e.api.put(epObject("web", "b2"))
		expectEvents(t, w, "ADDED web[a1]", "MODIFIED web[]")
	})
}

func TestNodeMovesSite(t *testing.T) {
	bothEncodings(t, func(t *testing.T, mt string) {
		// More slices than a watcher may lag.
		e := newSiteEnv(t, "a", func(c *Config) { c.WatcherBuffer = 2 })
		for _, n := range []string{"s1", "s2", "s3"} {
			e.api.put(epSlice(n, "a2", "b1"))
		}
		client := e.client(mt).DiscoveryV1().EndpointSlices("")
		w, err := client.Watch(ctx(t), metav1.ListOptions{AllowWatchBookmarks: true})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Stop()
		expectEvents(t, w, "ADDED s1[a2]", "ADDED s2[a2]", "ADDED s3[a2]")
		e.waitWatches(1)
		e.api.put(epSlice("s1", "a3", "b1"))
		expectEvents(t, w, "MODIFIED s1[a3]")
		lists := e.api.lists(slicesPath)
		e.move("b")
		// Oldest first, then the bookmark.
		expectEvents(t, w, "MODIFIED s2[b1]", "MODIFIED s3[b1]", "MODIFIED s1[b1]", "BOOKMARK []")
		e.api.put(epSlice("s1", "a3", "b2"))
		expectEvents(t, w, "MODIFIED s1[b2]")
		e.move("")
		expectEvents(t, w, "MODIFIED s2[]", "MODIFIED s3[]", "MODIFIED s1[]")
		if n := e.api.lists(slicesPath); n != lists {
			t.Fatalf("%d lists upstream", n-lists)
		}
	})
}

// TestResumeAcrossMove resumes a watch that was not there when the node moved.
func TestResumeAcrossMove(t *testing.T) {
	e := newSiteEnv(t, "a")
	e.api.put(epSlice("s1", "a2", "b1"))
	e.api.put(epSlice("s2", "a2", "b1"))
	client := e.client(mediaProto).DiscoveryV1().EndpointSlices("")
	list, err := client.List(ctx(t), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	resume := func(rv string, want ...string) {
		t.Helper()
		w, err := client.Watch(ctx(t), metav1.ListOptions{ResourceVersion: rv})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Stop()
		if len(want) > 0 {
			expectEvents(t, w, want...)
		}
		select {
		case ev := <-w.ResultChan():
			t.Fatalf("event %s %s", ev.Type, show(ev.Object))
		case <-time.After(100 * time.Millisecond):
		}
	}
	resume(list.ResourceVersion)
	e.move("b")
	resume(list.ResourceVersion, "MODIFIED s1[b1]", "MODIFIED s2[b1]")
	// So too when it was cut half way through them.
	resume("102", "MODIFIED s1[b1]", "MODIFIED s2[b1]")
	e.move("a")
	e.waitWatches(1)
	last := e.api.put(epSlice("s1", "a3", "b1")).(*discoveryv1.EndpointSlice)
	waitFor(t, 2*time.Second, "the update", func() bool {
		obj, err := e.cache.Stored(proxyUser, discoveryv1.SchemeGroupVersion.WithResource("endpointslices"), "apps", "s1")
		return err == nil && show(obj) == "s1[a3]"
	})
	// What changed since the move comes last: a client cut before it must get the rest again.
	resume(list.ResourceVersion, "MODIFIED s2[a2]", "MODIFIED s1[a3]")
	resume(last.ResourceVersion) // of the present view already

	e.cache.SetView(nil)
	resume(last.ResourceVersion, "MODIFIED s2[a2 b1]", "MODIFIED s1[a3 b1]")

	// After a restart nobody knows what the client saw: it may have moved meanwhile.
	e.tun.set(true)
	e.site = "b"
	e.restart()
	client = e.client(mediaProto).DiscoveryV1().EndpointSlices("")
	resume(last.ResourceVersion, "MODIFIED s2[b1]", "MODIFIED s1[b1]")
}

// TestResumeAcrossMoveAndDelete also misses a delete, before the move or after it.
func TestResumeAcrossMoveAndDelete(t *testing.T) {
	for _, moveFirst := range []bool{true, false} {
		e := newSiteEnv(t, "a")
		e.api.put(epSlice("kept", "a2", "b1"))
		e.api.put(epSlice("gone", "a2", "b1"))
		client := e.client(mediaProto).DiscoveryV1().EndpointSlices("")
		w, err := client.Watch(ctx(t), metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Stop()
		events(t, w, 2)
		e.waitWatches(1)
		if moveFirst {
			e.move("b")
			expectEvents(t, w, "MODIFIED kept[b1]", "MODIFIED gone[b1]")
		}
		e.api.remove(epSlice("gone"))
		events(t, w, 1)
		if !moveFirst {
			e.move("b")
		}
		again, err := client.Watch(ctx(t), metav1.ListOptions{ResourceVersion: "102"})
		if err != nil {
			t.Fatal(err)
		}
		defer again.Stop()
		site := map[bool]string{true: "b1", false: "a2"}[moveFirst]
		expectEvents(t, again, "MODIFIED kept[b1]", "DELETED gone["+site+"]")
	}
}

func TestChangesMissedOfflineAreFiltered(t *testing.T) {
	e := newSiteEnv(t, "a")
	for _, n := range []string{"gone", "local", "remote"} {
		e.api.put(epSlice(n, "a1", "b1"))
	}
	w, err := e.client(mediaProto).DiscoveryV1().EndpointSlices("").Watch(ctx(t), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	events(t, w, 3)
	e.waitWatches(1)
	e.tun.set(true)
	e.api.put(epSlice("remote", "a1", "b2"))
	e.api.put(epSlice("local", "a2", "b1"))
	e.api.remove(epSlice("gone"))
	e.api.compact() // so the set is listed again
	e.tun.set(false)
	expectEvents(t, w, "DELETED gone[a1]", "MODIFIED local[a2]")
	e.api.put(epSlice("end", "a1"))
	expectEvents(t, w, "ADDED end[a1]")
}

func TestPassedThroughWatch(t *testing.T) {
	for _, path := range []string{
		slicesPath + "?watch=1&x=y&allowWatchBookmarks=true&resourceVersion=100",
		"/apis/discovery.k8s.io/v1/watch/endpointslices?allowWatchBookmarks=true&resourceVersion=100",
	} {
		e := newSiteEnv(t, "a")
		e.expect(http.StatusOK, e.tok, slicesPath) // at 100
		e.api.put(epSlice("web", "a1", "b1"))
		w := e.watch(e.tok, path)
		next := func(typ, want string) metav1.WatchEvent {
			t.Helper()
			ev := w.next()
			obj, err := decode(ev.Object.Raw)
			if err != nil || ev.Type != typ || (want != "" && show(obj) != want) {
				t.Fatalf("%s %s %v, want %s %s", ev.Type, ev.Object.Raw, err, typ, want)
			}
			return ev
		}
		next("ADDED", "web[a1]")
		e.api.put(epSlice("web", "a1", "b2"))
		e.api.bookmark()
		next("BOOKMARK", "")
		e.api.put(epSlice("web", "b2"))
		next("MODIFIED", "web[]")
		e.api.remove(epSlice("web"))
		next("DELETED", "web[]")
		e.move("b")
		if ev := next("ERROR", ""); !strings.Contains(string(ev.Object.Raw), `"code":410`) {
			t.Fatalf("%s", ev.Object.Raw)
		}
		if ev, ok := <-w.events; ok {
			t.Fatalf("goes on: %+v", ev)
		}
		e.waitWatches(0)
	}
}

func TestPassedThroughWatchEndsWithItsClient(t *testing.T) {
	e := newSiteEnv(t, "a")
	w := e.watch(e.tok, slicesPath+"?watch=1&x=y&resourceVersion=0")
	e.waitWatches(1)
	w.resp.Body.Close()
	e.waitWatches(0)
}

// TestPassedThroughResume resumes from a resourceVersion of before the present view.
func TestPassedThroughResume(t *testing.T) {
	e := newSiteEnv(t, "a")
	rv := e.api.put(epSlice("web", "a2", "b1")).(*discoveryv1.EndpointSlice).ResourceVersion
	watch := slicesPath + "?watch=1&x=y&timeoutSeconds=1&resourceVersion=" + rv
	list := func(query string) {
		t.Helper()
		e.expect(http.StatusOK, e.tok, slicesPath+query)
	}
	gone := func(watch string) {
		t.Helper()
		if ev := e.watch(e.tok, watch).next(); !isGone(ev) {
			t.Fatalf("%s: %s %s", watch, ev.Type, ev.Object.Raw)
		}
	}
	gone(watch) // it may be of before the start
	list("?limit=5&continue=0")
	gone(watch) // its first page may be of before
	list("?x=y&resourceVersion=0")
	e.expect(http.StatusOK, e.tok, watch)
	gone(slicesPath + "?watch=1&x=y&resourceVersion=1")

	e.move("b")
	gone(watch)
	e.expect(http.StatusOK, e.tok, slicesPath+"?watch=1&x=y&timeoutSeconds=1&resourceVersion=0")
	list("") // from the cache as well
	e.expect(http.StatusOK, e.tok, watch)

	for i, query := range []string{"?x=y", ""} {
		back := uint64(50 - 10*i)
		e.api.restore(back)
		list(query)
		e.expect(http.StatusOK, e.tok, fmt.Sprint(slicesPath, "?watch=1&x=y&timeoutSeconds=1&resourceVersion=", back))
	}
}

// TestPassedThroughListIsNotStale lists a resource whose watch cache in the apiserver is behind
// what another client was answered: a watch from there would get 410 each time.
func TestPassedThroughListIsNotStale(t *testing.T) {
	e := newSiteEnv(t, "a")
	e.api.staleRV = 100
	e.api.put(epSlice("web", "a1"))
	e.expect(http.StatusOK, e.tok, slicesPath)
	for _, from := range []string{"0", "100"} {
		var list corev1.EndpointsList
		if err := json.Unmarshal(e.expect(http.StatusOK, e.tok, endpointsPath+"?x=y&resourceVersion="+from), &list); err != nil {
			t.Fatal(err)
		}
		e.expect(http.StatusOK, e.tok, endpointsPath+"?watch=1&x=y&timeoutSeconds=1&resourceVersion="+list.ResourceVersion)
	}
}

func TestConsistent(t *testing.T) {
	for _, c := range []struct {
		first          uint64
		query, want    string
		wantConsistent bool
	}{
		{0, "resourceVersion=5&resourceVersionMatch=NotOlderThan", "", true},
		{0, "resourceVersion=5&resourceVersionMatch=NotOlderThan&sendInitialEvents=true", "resourceVersionMatch=NotOlderThan&sendInitialEvents=true", true},
		{0, "resourceVersion=5&resourceVersionMatch=Exact", "resourceVersion=5&resourceVersionMatch=Exact", false},
		{0, "limit=5&resourceVersion=5", "limit=5&resourceVersion=5", false},
		{0, "limit=5&resourceVersion=0", "limit=5", true},
		{0, "continue=x", "continue=x", false},
		{0, "continue=&resourceVersion=0", "continue=", true},
		{0, "resourceVersion=x", "resourceVersion=x", false},
		{7, "resourceVersion=6", "", true},
		{7, "resourceVersion=7", "resourceVersion=7", false},
		{7, "", "", true},
	} {
		v := newViewed(nil, nil)
		v.rv.Store(c.first)
		q, _ := url.ParseQuery(c.query)
		if got := v.consistent(q); got != c.wantConsistent || q.Encode() != c.want {
			t.Errorf("%d %s: %v %s", c.first, c.query, got, q.Encode())
		}
	}
}

// TestPassedThroughInformers has informers whose requests the cache does not answer itself: they
// follow changes and moves, and do not list again and again.
func TestPassedThroughInformers(t *testing.T) {
	for _, watchList := range []bool{true, false} {
		t.Run(fmt.Sprint("watchList=", watchList), func(t *testing.T) {
			e := newSiteEnv(t, "a")
			e.api.put(epSlice("web", "a2", "b1"))
			cfg := &rest.Config{Host: e.local.URL, BearerToken: e.tok, Impersonate: rest.ImpersonationConfig{UserName: "someone"}}
			client := kubernetes.NewForConfigOrDie(cfg).DiscoveryV1().EndpointSlices("")
			c := ctx(t)
			store, ctl := toolscache.NewInformerWithOptions(toolscache.InformerOptions{
				ListerWatcher: &toolscache.ListWatch{
					ListFunc: func(o metav1.ListOptions) (runtime.Object, error) { return client.List(c, o) },
					WatchFunc: func(o metav1.ListOptions) (watch.Interface, error) {
						if o.SendInitialEvents != nil && !watchList {
							return nil, apierrors.NewInvalid(schema.GroupKind{}, "", nil)
						}
						return client.Watch(c, o)
					},
				},
				ObjectType: &discoveryv1.EndpointSlice{}, Handler: toolscache.ResourceEventHandlerFuncs{},
			})
			go ctl.RunWithContext(c)
			check := func(want string) {
				t.Helper()
				waitFor(t, 8*time.Second, want, func() bool {
					l := store.List()
					return len(l) == 1 && show(l[0].(*discoveryv1.EndpointSlice)) == want
				})
			}
			check("web[a2]")
			e.waitWatches(1)
			lists := e.api.lists(slicesPath)
			if !watchList && lists > 2 {
				t.Fatalf("%d lists", lists)
			}
			e.api.put(epSlice("web", "a3", "b1"))
			check("web[a3]")
			if n := e.api.lists(slicesPath); n != lists {
				t.Fatalf("%d lists more", n-lists)
			}
			streams := func() (n int) {
				for _, r := range e.api.requests(http.MethodGet, slicesPath) {
					if strings.Contains(r.query, "sendInitialEvents") {
						n++
					}
				}
				return n
			}
			n := streams()
			e.local.CloseClientConnections() // it resumes
			e.api.put(epSlice("web", "a4", "b1"))
			check("web[a4]")
			if streams() != n || e.api.lists(slicesPath) != lists {
				t.Fatal("it listed again")
			}
			e.move("b")
			check("web[b1]")
			e.waitWatches(1)
			e.api.put(epSlice("web", "a3", "b2"))
			check("web[b2]")
		})
	}
}

// TestOddPaths asks for objects by paths that the cache must not take for others.
func TestOddPaths(t *testing.T) {
	e := newSiteEnv(t, "a")
	e.api.put(epSlice("web", "a1", "b1"))
	e.api.put(epObject("web", "a1", "b1"))
	for _, path := range []string{
		"/api/v1/namespaces//endpoints",
		"/api/v1/namespaces//endpoints?x=y",
		"/api/v1/namespaces//endpoints?watch=1&timeoutSeconds=1&resourceVersion=0",
		"/api/v1/watch/namespaces//endpoints?timeoutSeconds=1&resourceVersion=0",
		"//api/v1/endpoints",
		"/api/v1/namespaces%2Fapps%2Fendpoints",
	} {
		if body := string(e.expect(http.StatusOK, e.tok, path)); !strings.Contains(body, "a1") || strings.Contains(body, "b1") {
			t.Errorf("%s: %s", path, body)
		}
	}
	if resp, body := e.get(e.tok, "/api/v1/namespaces//endpoints", acceptTable); resp.StatusCode != http.StatusNotAcceptable {
		t.Errorf("a Table: %d %s", resp.StatusCode, body)
	}
	for _, path := range []string{
		"/api/v1/./endpoints",
		"/api/v1/%2e/endpoints",
		"/api/v1/pods/../endpoints",
		"/api/v1/namespaces/apps/./endpoints",
		"/api/v1/namespaces/apps%252Fendpoints",
		"/api/v1/namespaces/apps%252Fendpoints%252Fweb",
		"/apis/discovery.k8s.io/./v1/endpointslices",
	} {
		if resp, body := e.get(e.tok, path, mediaJSON); resp.StatusCode != http.StatusNotFound || strings.Contains(string(body), "b1") {
			t.Errorf("%s: %d %s", path, resp.StatusCode, body)
		}
	}
}

func TestNoWatchByWebSocket(t *testing.T) {
	e := newSiteEnv(t, "a")
	e.api.put(epSlice("web", "a1", "b1"))
	resp, body := e.do(http.MethodGet, e.tok, slicesPath+"?watch=1&timeoutSeconds=1&resourceVersion=0", mediaJSON, nil,
		"Connection", "Upgrade", "Upgrade", "websocket")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "a1") || strings.Contains(string(body), "b1") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
}

func TestStored(t *testing.T) {
	e := newSiteEnv(t, "a")
	e.api.put(epSlice("web", "a1", "b1"))
	gvr := discoveryv1.SchemeGroupVersion.WithResource("endpointslices")
	if _, err := e.cache.Stored(proxyUser, gvr, "apps", "web"); err == nil {
		t.Fatal("found with nothing stored")
	}
	e.expect(http.StatusOK, e.tok, slicesPath)
	if obj, err := e.cache.Stored(proxyUser, gvr, "apps", "web"); err != nil || show(obj) != "web[a1]" {
		t.Fatalf("%v %v", obj, err)
	}
}

// TestInformers runs the informers of kube-proxy and CoreDNS through moves, updates, deletes
// and an outage, and compares what they hold at each step.
func TestInformers(t *testing.T) {
	bothEncodings(t, func(t *testing.T, mt string) {
		e := newSiteEnv(t, "a")
		headless := func(nodes ...string) *discoveryv1.EndpointSlice {
			s := epSlice("headless", nodes...)
			s.Labels[corev1.IsHeadlessService] = ""
			return s
		}
		e.api.put(epSlice("web", "a1", "a2", "b1"))
		e.api.put(epSlice("db", "b1"))
		e.api.put(headless("a2", "b2"))

		cs := e.client(mt)
		stores := map[string]toolscache.Store{}
		for name, sel := range map[string]string{"kube-proxy": proxySelector, "coredns": ""} {
			f := informers.NewSharedInformerFactoryWithOptions(cs, 50*time.Millisecond, // it resyncs all the time
				informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = sel }))
			stores[name] = f.Discovery().V1().EndpointSlices().Informer().GetStore()
			t.Cleanup(f.Shutdown) // after the context of Start has ended
			f.Start(ctx(t).Done())
		}
		held := func(name string) string {
			var out []string
			for _, o := range stores[name].List() {
				out = append(out, show(o.(*discoveryv1.EndpointSlice)))
			}
			slices.Sort(out)
			return strings.Join(out, " ")
		}
		check := func(what, proxy, dns string) {
			t.Helper()
			var got string
			for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
				if got = held("kube-proxy") + " | " + held("coredns"); got == proxy+" | "+dns {
					return
				}
			}
			t.Fatalf("%s: %s, want %s | %s", what, got, proxy, dns)
		}
		check("start", "db[] web[a1 a2]", "db[] headless[a2] web[a1 a2]")
		e.waitWatches(2)
		e.move("b")
		check("moved", "db[b1] web[a1 b1]", "db[b1] headless[b2] web[a1 b1]")
		e.api.put(epSlice("web", "a2", "b1", "b2"))
		e.api.remove(epSlice("db"))
		check("updated", "web[b1 b2]", "headless[b2] web[b1 b2]")

		e.tun.set(true)
		e.move("a")
		check("moved while offline", "web[a2]", "headless[a2] web[a2]")
		e.api.put(epSlice("web", "a1", "b1"))
		e.api.put(epSlice("new", "a2", "b1"))
		e.api.remove(headless())
		e.api.compact()
		e.tun.set(false)
		check("back online", "new[a2] web[a1]", "new[a2] web[a1]")

		// The label selector goes by the Service's labels, as unfiltered.
		e.api.put(headless("a1", "b1"))
		web := epSlice("web", "a1", "b1")
		web.Labels["service.kubernetes.io/service-proxy-name"] = "other"
		e.api.put(web)
		open := epSlice("new", "a2", "b1")
		open.Labels[optOutLabel] = "false"
		e.api.put(open)
		check("relabelled", "new[a2 b1]", "headless[a1] new[a2 b1] web[a1]")

		e.local.CloseClientConnections()
		e.move("b")
		check("cut and moved", "new[a2 b1]", "headless[a1 b1] new[a2 b1] web[a1 b1]")
	})
}

// TestHandlerSeesMove is of kube-proxy's kind of informer, with one handler: it must be told, not
// only its store.
func TestHandlerSeesMove(t *testing.T) {
	e := newSiteEnv(t, "a")
	e.api.put(epSlice("web", "a1", "b1"))
	f := informers.NewSharedInformerFactory(e.client(mediaProto), time.Hour)
	updates := make(chan string, 10)
	_, err := f.Discovery().V1().EndpointSlices().Informer().AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    func(o any) { updates <- show(o.(runtime.Object)) },
		UpdateFunc: func(_, o any) { updates <- show(o.(runtime.Object)) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Shutdown) // after the context of Start has ended
	f.Start(ctx(t).Done())
	next := func(want string) {
		t.Helper()
		select {
		case got := <-updates:
			if got != want {
				t.Fatalf("%s, want %s", got, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("not told of %s", want)
		}
	}
	next("web[a1]")
	e.waitWatches(1)
	e.move("b")
	next("web[a1 b1]")
	e.move("")
	next("web[a1]")
}

// TestMovesUnderLoad moves the node while slices change and watches come and go: the last view
// is what every client ends with.
func TestMovesUnderLoad(t *testing.T) {
	e := newSiteEnv(t, "a", func(c *Config) { c.WatcherBuffer = 3 }) // some fall behind
	f := informers.NewSharedInformerFactory(e.client(mediaProto), 0)
	store := f.Discovery().V1().EndpointSlices().Informer().GetStore()
	t.Cleanup(f.Shutdown) // after the context of Start has ended
	f.Start(ctx(t).Done())
	var wg sync.WaitGroup
	for _, name := range []string{"s1", "s2", "s3"} {
		wg.Go(func() {
			for i := range 50 {
				e.api.put(epSlice(name, fmt.Sprint("a", 2+i%3), fmt.Sprint("b", 2+i%3)))
			}
		})
	}
	wg.Go(func() {
		for i := range 50 {
			e.move([]string{"b", "a"}[i%2])
			if i%10 == 0 {
				e.local.CloseClientConnections()
			}
		}
	})
	wg.Wait()
	e.move("b")
	want := "s1[b3] s2[b3] s3[b3]" // of i = 49
	waitFor(t, 8*time.Second, want, func() bool {
		var out []string
		for _, o := range store.List() {
			out = append(out, show(o.(*discoveryv1.EndpointSlice)))
		}
		slices.Sort(out)
		return strings.Join(out, " ") == want
	})
}

// TestObjectWithItems gets a custom resource that looks like a list.
func TestObjectWithItems(t *testing.T) {
	e := newSiteEnv(t, "a")
	pool := unstructuredObj("crd.projectcalico.org/v1", "IPPool", "", "p")
	pool.Object["items"] = []any{map[string]any{"cidr": "10.1.0.0/16"}}
	e.api.put(pool)
	body := e.expect(http.StatusOK, e.tok, "/apis/crd.projectcalico.org/v1/ippools/p")
	if !strings.Contains(string(body), "10.1.0.0/16") || !strings.Contains(string(body), `"IPPool"`) {
		t.Fatalf("%s", body)
	}
	e.tun.set(true)
	if off := e.expect(http.StatusOK, e.tok, "/apis/crd.projectcalico.org/v1/ippools/p"); string(off) != string(body) {
		t.Fatalf("offline: %s", off)
	}
}

// The filter is of the node, not of what the apiserver said about a token.
func TestFilteredForATokenNeverSeen(t *testing.T) {
	e := newSiteEnv(t, "a", knowsOffline)
	e.api.put(epSlice("s", "a2", "b1"))
	e.api.put(epObject("e", "a1", "b1"))
	for _, p := range []string{slicesPath, endpointsPath} {
		e.expect(http.StatusOK, e.tok, p)
	}
	e.waitKeys()
	e.tun.set(true)
	e.restart()
	e.tok = e.api.issuer.Token(proxyUser, time.Now().Add(time.Hour))
	c := e.client(mediaProto)
	l, err := c.DiscoveryV1().EndpointSlices("").List(ctx(t), metav1.ListOptions{})
	if err != nil || showSlices(l.Items) != "s[a2]" {
		t.Fatalf("list: %v %v", l, err)
	}
	s, err := c.DiscoveryV1().EndpointSlices("apps").Get(ctx(t), "s", metav1.GetOptions{})
	if err != nil || show(s) != "s[a2]" {
		t.Fatalf("get: %v %v", s, err)
	}
	ep, err := c.CoreV1().Endpoints("apps").Get(ctx(t), "e", metav1.GetOptions{})
	if err != nil || show(ep) != "e[a1]" {
		t.Fatalf("endpoints: %v %v", ep, err)
	}
	w, err := c.DiscoveryV1().EndpointSlices("").Watch(ctx(t), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	expectEvents(t, w, "ADDED s[a2]")
	e.move("b")
	expectEvents(t, w, "MODIFIED s[b1]")
	e.expect(http.StatusServiceUnavailable, e.tok, slicesPath+"?resourceVersion=1&resourceVersionMatch=Exact")
}
