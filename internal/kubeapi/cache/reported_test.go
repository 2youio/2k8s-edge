package cache

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/utils/ptr"
)

const (
	webPath   = "/api/v1/namespaces/apps/pods/web"
	webStatus = webPath + "/status"
	oldIP     = "10.244.1.2"
	newIP     = "10.244.1.5"
)

// podStatus has the phase Running.
func podStatus(ready bool, ips ...string) corev1.PodStatus {
	s := corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{
		{Type: corev1.PodReady, Status: map[bool]corev1.ConditionStatus{true: corev1.ConditionTrue, false: corev1.ConditionFalse}[ready]}}}
	for i, ip := range ips {
		if i == 0 {
			s.PodIP = ip
		}
		s.PodIPs = append(s.PodIPs, corev1.PodIP{IP: ip})
	}
	return s
}

func podRef(name string) *corev1.ObjectReference {
	return &corev1.ObjectReference{Kind: "Pod", Namespace: "apps", Name: name, UID: types.UID("uid-" + name)}
}

// webSlice has pod web at ip and pod far of another node of the site, both ready.
func webSlice(ip string) *discoveryv1.EndpointSlice {
	s := epSlice("web", "a1", "a2")
	s.Endpoints[0].Addresses, s.Endpoints[0].TargetRef = []string{ip}, podRef("web")
	s.Endpoints[1].Addresses, s.Endpoints[1].TargetRef = []string{"10.244.2.2"}, podRef("far")
	return s
}

// webEndpoints has the same: these show a node in a site only its own pods.
func webEndpoints(ip string) *corev1.Endpoints {
	e := epObject("web", "a1", "a2")
	as := e.Subsets[0].Addresses
	as[0].IP, as[0].TargetRef = ip, podRef("web")
	as[1].IP, as[1].TargetRef = "10.244.2.2", podRef("far")
	return e
}

// where is what obj says of addresses: "web 10.244.1.2 10.244.2.2-", "-" for not ready.
func where(obj runtime.Object) string {
	mark := func(ready bool) string { return map[bool]string{false: "-"}[ready] }
	var out []string
	switch o := obj.(type) {
	case *corev1.Pod:
		out = []string{o.Name}
		for _, ip := range o.Status.PodIPs {
			out = append(out, ip.IP+mark(podReady(&o.Status)))
		}
	case *discoveryv1.EndpointSlice:
		out = []string{o.Name}
		for _, e := range o.Endpoints {
			out = append(out, e.Addresses[0]+mark(ptr.Deref(e.Conditions.Ready, true)))
		}
	case *corev1.Endpoints:
		out = []string{o.Name}
		for _, s := range o.Subsets {
			for _, a := range s.Addresses {
				out = append(out, a.IP)
			}
			for _, a := range s.NotReadyAddresses {
				out = append(out, a.IP+"-")
			}
		}
	}
	return strings.Join(out, " ")
}

// reportEnv has pod web of the kubelet's node, pod far of another, and a Service of both.
type reportEnv struct {
	*siteEnv
	mt string
}

func newReportEnv(t *testing.T, mt string, cfg ...func(*Config)) *reportEnv {
	e := &reportEnv{newSiteEnv(t, "a", cfg...), mt}
	web, far := pod("apps", "web", "edge-0001", nil), pod("apps", "far", "a2", nil)
	web.Status, far.Status = podStatus(true, oldIP), podStatus(true, "10.244.2.2")
	e.api.put(web)
	e.api.put(far)
	e.api.put(webSlice(oldIP))
	e.api.put(webEndpoints(oldIP))
	e.api.put(&corev1.Service{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"}, ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "web"}})
	if _, err := e.client(mt).CoreV1().Services("").List(ctx(t), metav1.ListOptions{}); err != nil {
		t.Fatal(err)
	}
	e.kubelet(http.MethodGet, kubeletPods, "", nil)
	return e
}

// stored counts the reports on disk.
func (e *reportEnv) stored() int {
	e.t.Helper()
	left, err := records[types.UID, podReport](e.store, bucketReports)
	if err != nil {
		e.t.Fatal(err)
	}
	return len(left)
}

// watches are watches of the Pods, EndpointSlices and Endpoints, past their first events.
func (e *reportEnv) watches(opts metav1.ListOptions, first int) map[string]watch.Interface {
	e.t.Helper()
	cs := e.client(e.mt)
	out := map[string]watch.Interface{}
	for name, open := range map[string]func() (watch.Interface, error){
		"pods":      func() (watch.Interface, error) { return cs.CoreV1().Pods("").Watch(ctx(e.t), opts) },
		"slices":    func() (watch.Interface, error) { return cs.DiscoveryV1().EndpointSlices("").Watch(ctx(e.t), opts) },
		"endpoints": func() (watch.Interface, error) { return cs.CoreV1().Endpoints("").Watch(ctx(e.t), opts) },
	} {
		w, err := open()
		if err != nil {
			e.t.Fatal(err)
		}
		e.t.Cleanup(w.Stop)
		out[name] = w
		if n := first; n > 0 {
			if name == "pods" {
				n++
			}
			for range n {
				nextWhere(e.t, w)
			}
		}
	}
	return out
}

func nextWhere(t *testing.T, w watch.Interface) string {
	t.Helper()
	select {
	case ev, ok := <-w.ResultChan():
		if !ok {
			return "ended"
		}
		return string(ev.Type) + " " + where(ev.Object)
	case <-time.After(5 * time.Second):
		return "nothing"
	}
}

func quiet(t *testing.T, w watch.Interface) {
	t.Helper()
	select {
	case ev := <-w.ResultChan():
		t.Fatalf("event %s %s", ev.Type, where(ev.Object))
	case <-time.After(300 * time.Millisecond):
	}
}

// shown is what lists and then gets say.
func (e *reportEnv) shown() string {
	e.t.Helper()
	cs := e.client(e.mt)
	pods, err1 := cs.CoreV1().Pods("apps").List(ctx(e.t), metav1.ListOptions{FieldSelector: "metadata.name=web"})
	eps, err2 := cs.DiscoveryV1().EndpointSlices("").List(ctx(e.t), metav1.ListOptions{})
	old, err3 := cs.CoreV1().Endpoints("").List(ctx(e.t), metav1.ListOptions{})
	p, err4 := cs.CoreV1().Pods("apps").Get(ctx(e.t), "web", metav1.GetOptions{})
	s, err5 := cs.DiscoveryV1().EndpointSlices("apps").Get(ctx(e.t), "web", metav1.GetOptions{})
	if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, o := range []runtime.Object{&pods.Items[0], &eps.Items[0], &old.Items[0], p, s} {
		out = append(out, where(o))
	}
	return strings.Join(out, ", ")
}

// shownAt is shown with pod web at ip.
func shownAt(ip string) string {
	return strings.ReplaceAll("web X, web X 10.244.2.2, web X, web X, web X 10.244.2.2", "X", ip)
}

// modifiedAt are the events of watches with pod web at ip.
func modifiedAt(ip string) map[string]string {
	return map[string]string{"pods": "MODIFIED web " + ip, "slices": "MODIFIED web " + ip + " 10.244.2.2", "endpoints": "MODIFIED web " + ip}
}

func (e *reportEnv) await(ip string) {
	e.t.Helper()
	waitFor(e.t, 5*time.Second, ip, func() bool { return e.shown() == shownAt(ip) })
}

// patchFor is the kubelet's patch that gives p status next.
func patchFor(t *testing.T, p *corev1.Pod, next corev1.PodStatus) []byte {
	t.Helper()
	bare := func(s corev1.PodStatus) []byte {
		data, err := json.Marshal(corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: p.UID}, Status: s})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	patch, err := strategicpatch.CreateTwoWayMergePatch(bare(p.Status), bare(next), corev1.Pod{})
	if err != nil {
		t.Fatal(err)
	}
	return []byte(strings.Replace(string(patch), "{", `{"metadata":{"uid":"`+string(p.UID)+`"},`, 1))
}

// sync does what the kubelet's status manager does for pod web: it gets the pod, and patches its
// status unless that is as wanted. It returns the patch's status code, 0 without one.
func (e *reportEnv) sync(next corev1.PodStatus) int {
	e.t.Helper()
	rec := e.kubelet(http.MethodGet, webPath, mediaProto, nil)
	obj, err := decode(rec.Body.Bytes())
	p, ok := obj.(*corev1.Pod)
	if err != nil || !ok {
		e.t.Fatalf("the kubelet's get: %d %v", rec.Code, err)
	}
	if sameToClients(&p.Status, &next) {
		return 0
	}
	rec = e.kubeletPatch(webStatus, string(types.StrategicMergePatchType), patchFor(e.t, p, next))
	if after := rec.Header().Get("Retry-After"); rec.Code == http.StatusServiceUnavailable && after != "" {
		e.t.Fatalf("client-go would repeat it after %s s", after)
	}
	return rec.Code
}

func TestReportedAddress(t *testing.T) {
	bothEncodings(t, func(t *testing.T, mt string) {
		e := newReportEnv(t, mt)
		defer e.kubeletWatch(kubeletPods + "&watch=1")()
		if got := e.shown(); got != shownAt(oldIP) {
			t.Fatal(got)
		}
		ws := e.watches(metav1.ListOptions{}, 1)
		e.waitWatches(4)
		e.tun.set(true)
		if code := e.sync(podStatus(true, newIP)); code != http.StatusServiceUnavailable {
			t.Fatalf("offline: %d", code)
		}
		for name, want := range modifiedAt(newIP) {
			if got := nextWhere(t, ws[name]); got != want {
				t.Fatalf("%s: %s, want %s", name, got, want)
			}
		}
		if got := e.shown(); got != shownAt(newIP) {
			t.Fatal(got)
		}
		// It is still to be sent, as often as it takes, and that is no news.
		for range 2 {
			if code := e.sync(podStatus(true, newIP)); code != http.StatusServiceUnavailable {
				t.Fatalf("the kubelet takes it for delivered: %d", code)
			}
		}
		quiet(t, ws["pods"])

		e.restart()
		if got := e.shown(); got != shownAt(newIP) {
			t.Fatalf("after a restart: %s", got)
		}
		defer e.kubeletWatch(kubeletPods + "&watch=1")()
		ws = e.watches(metav1.ListOptions{}, 1)
		e.tun.set(false)
		if code := e.sync(podStatus(true, newIP)); code != http.StatusOK {
			t.Fatalf("online: %d", code)
		}
		if got := nextWhere(t, ws["pods"]); got != "MODIFIED web 10.244.1.5" {
			t.Fatal(got)
		}
		// The slices' controller is slower.
		if got := e.shown(); got != shownAt(newIP) {
			t.Fatalf("delivered: %s", got)
		}
		quiet(t, ws["slices"])
		if n := e.stored(); n != 0 {
			t.Fatalf("still stored: %d reports stored", n)
		}
		// From here on the apiserver's word counts.
		s := webSlice(newIP)
		s.Endpoints[0].Conditions.Ready = ptr.To(false)
		e.api.put(s)
		if got := nextWhere(t, ws["slices"]); got != "MODIFIED web 10.244.1.5- 10.244.2.2" {
			t.Fatal(got)
		}
	})
}

// TestReportedAndResumed resumes watches from before a report, while nobody watched.
func TestReportedAndResumed(t *testing.T) {
	e := newReportEnv(t, mediaProto)
	list, err := e.client(e.mt).CoreV1().Endpoints("").List(ctx(t), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.client(e.mt).CoreV1().Pods("").List(ctx(t), metav1.ListOptions{}); err != nil {
		t.Fatal(err)
	}
	e.shown()
	from := metav1.ListOptions{ResourceVersion: list.ResourceVersion}
	want := modifiedAt(newIP)
	expect := func(when string) {
		t.Helper()
		for name, w := range e.watches(from, 0) {
			got := nextWhere(t, w)
			if name == "pods" && strings.Contains(got, "far") { // the set comes again
				got = nextWhere(t, w)
			}
			if got != want[name] {
				t.Fatalf("%s, %s: %s", when, name, got)
			}
			w.Stop()
		}
	}
	e.tun.set(true)
	e.sync(podStatus(true, newIP))
	e.await(newIP)
	expect("resumed")
	e.restart()
	expect("restarted")

	// Back at the address the apiserver has: the report is void.
	e.sync(podStatus(true, "10.244.1.6"))
	e.await("10.244.1.6")
	p, _ := decode(e.kubelet(http.MethodGet, webPath, mediaProto, nil).Body.Bytes())
	back := podStatus(true, oldIP)
	back.Conditions[0].LastTransitionTime = metav1.Now() // so that there is a patch
	e.kubeletPatch(webStatus, string(types.StrategicMergePatchType), patchFor(t, p.(*corev1.Pod), back))
	e.await(oldIP)
	e.restart()
	want = modifiedAt(oldIP)
	expect("void and restarted")
}

func (e *env) kubeletPatch(path, contentType string, patch []byte) *httptest.ResponseRecorder {
	r := kubeletRequest(kubeletUser, path)
	r.Method, r.Body, r.ContentLength = http.MethodPatch, io.NopCloser(bytes.NewReader(patch)), int64(len(patch))
	r.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	e.cache.ServeHTTP(rec, r)
	return rec
}

// TestOnlyTheKubeletReports: nobody else, and only of its own pods, changes what clients see.
func TestOnlyTheKubeletReports(t *testing.T) {
	e := newReportEnv(t, mediaJSON)
	e.shown()
	e.kubelet(http.MethodGet, "/api/v1/namespaces/apps/pods/far", "", nil)
	e.kubelet(http.MethodGet, webPath, "", nil)
	e.tun.set(true)
	web := pod("apps", "web", "edge-0001", nil)
	web.UID, web.Status = "uid-web", podStatus(true, oldIP)
	good := patchFor(t, web, podStatus(true, newIP))
	const strategic = string(types.StrategicMergePatchType)
	resp, _ := e.do(http.MethodPatch, e.tok, webStatus, "", bytes.NewReader(good), "Content-Type", strategic)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("a ServiceAccount: %d", resp.StatusCode)
	}
	other := web.DeepCopy()
	other.UID = "uid-other"
	far := pod("apps", "far", "a2", nil)
	far.UID, far.Status = "uid-far", podStatus(true, "10.244.2.2")
	for name, c := range map[string]struct {
		path, contentType string
		patch             []byte
	}{
		"another pod of the name": {webStatus, strategic, patchFor(t, other, podStatus(true, newIP))},
		"another node's pod":      {"/api/v1/namespaces/apps/pods/far/status", strategic, patchFor(t, far, podStatus(true, newIP))},
		"an unknown pod":          {"/api/v1/namespaces/apps/pods/none/status", strategic, good},
		"no patch":                {webStatus, strategic, []byte("{")},
		"the pod itself":          {webPath, strategic, good},
		"a dry run":               {webStatus + "?dryRun=All", strategic, good},
		"another kind of patch":   {webStatus, string(types.MergePatchType), good},
	} {
		if rec := e.kubeletPatch(c.path, c.contentType, c.patch); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	if n := e.stored(); n != 0 {
		t.Fatalf("reported: %d reports stored", n)
	}
	if rec := e.kubeletPatch(webStatus, strategic, good); rec.Code != http.StatusServiceUnavailable {
		t.Fatal(rec.Code)
	}
	if n := e.stored(); n != 1 {
		t.Fatalf("not reported: %d reports stored", n)
	}
}

// TestReportEnds covers how a report goes other than by the kubelet's next patch.
func TestReportEnds(t *testing.T) {
	for name, end := range map[string]func(*reportEnv){
		"the apiserver had got it": func(e *reportEnv) {
			web := pod("apps", "web", "edge-0001", nil)
			web.Status = podStatus(true, newIP)
			e.api.put(web)
		},
		"the pod is gone": func(e *reportEnv) { e.api.remove(pod("apps", "web", "", nil)) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newReportEnv(t, mediaProto)
			defer e.kubeletWatch(kubeletPods + "&watch=1")()
			e.waitWatches(1)
			e.tun.set(true)
			e.sync(podStatus(true, newIP))
			end(e)
			if n := e.stored(); n != 1 {
				t.Fatalf("%d reports stored", n)
			}
			e.tun.set(false)
			waitFor(t, 10*time.Second, "the report to go", func() bool {
				return e.stored() == 0
			})
		})
	}
}

// TestRefusedStatusIsNoReport: what the apiserver refuses is not shown, or not any more.
func TestRefusedStatusIsNoReport(t *testing.T) {
	e := newReportEnv(t, mediaProto)
	e.shown()
	e.kubelet(http.MethodGet, webPath, "", nil)
	e.api.mu.Lock()
	e.api.writeStatus = http.StatusUnprocessableEntity
	e.api.mu.Unlock()
	refused := func() {
		t.Helper()
		if code := e.sync(podStatus(true, newIP)); code != http.StatusUnprocessableEntity {
			t.Fatal(code)
		}
		if n := e.stored(); n != 0 {
			t.Fatalf("%d reports stored", n)
		}
	}
	refused()
	e.tun.set(true)
	e.sync(podStatus(true, newIP))
	e.await(newIP)
	e.tun.set(false)
	refused()
	e.await(oldIP)
}

func TestReportedView(t *testing.T) {
	const old6, new6 = "fd00::2", "fd00::5"
	report := func(s corev1.PodStatus, delivered bool) reportedView {
		r := podReport{Status: s}
		if delivered {
			r.delivered = time.Now()
		}
		return reportedView{shownReports: &shownReports{pods: map[types.UID]podReport{"uid-web": r},
			service: func(n types.NamespacedName) *corev1.Service {
				switch n.Name {
				case "web":
					return &corev1.Service{}
				case "db":
					return &corev1.Service{Spec: corev1.ServiceSpec{PublishNotReadyAddresses: true}}
				}
				return nil
			}}}
	}
	for name, c := range map[string]struct {
		view reportedView
		of   string // the Service, web if empty
		ip   string // the apiserver's
		want string
	}{
		"ready at another address":  {report(podStatus(true, newIP), false), "", oldIP, newIP},
		"not ready":                 {report(podStatus(false, newIP), false), "", oldIP, newIP + "-"},
		"without an address yet":    {report(podStatus(false), false), "", oldIP, oldIP + "-"},
		"not ready, for a database": {report(podStatus(false, newIP), false), "db", oldIP, newIP},
		"not ready, for an unknown": {report(podStatus(false, newIP), false), "x", oldIP, newIP},
		"IPv6 of both":              {report(podStatus(true, newIP, new6), false), "", old6, new6},
		"delivered, slice behind":   {report(podStatus(true, newIP), true), "", oldIP, newIP},
		"delivered, slice newer":    {report(podStatus(false, newIP), true), "", newIP, newIP},
	} {
		slice, eps := webSlice(c.ip), webEndpoints(c.ip)
		if c.of != "" {
			slice.Labels[discoveryv1.LabelServiceName], eps.Name = c.of, c.of
		}
		had := slice.DeepCopy()
		s := c.view.Apply(slice).(*discoveryv1.EndpointSlice)
		if got := where(s); got != "web "+c.want+" 10.244.2.2" {
			t.Errorf("%s: slice %s", name, got)
		}
		if !slices.Equal(slice.Endpoints[0].Addresses, had.Endpoints[0].Addresses) || *slice.Endpoints[0].Conditions.Ready != true {
			t.Errorf("%s: the stored slice is changed", name)
		}
		got := strings.Fields(where(c.view.Apply(eps)))[1:]
		want := []string{c.want, "10.244.2.2"}
		slices.Sort(got)
		if slices.Sort(want); !slices.Equal(got, want) {
			t.Errorf("%s: endpoints %s", name, got)
		}
	}
	// A pod that is going away stays not ready, but may serve what it has.
	s := webSlice(oldIP)
	s.Endpoints[0].Conditions = discoveryv1.EndpointConditions{Ready: ptr.To(false), Serving: ptr.To(false), Terminating: ptr.To(true)}
	got := report(podStatus(true, newIP), false).Apply(s).(*discoveryv1.EndpointSlice).Endpoints[0]
	if got.Addresses[0] != newIP || *got.Conditions.Ready || !*got.Conditions.Serving {
		t.Errorf("terminating: %+v", got)
	}
}
