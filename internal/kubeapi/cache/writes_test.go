package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/2youio/2k8s-edge/internal/kubeapi/offlinewrites"
)

// Offline a create fails as online if the client's cache has the object, else as any write.
func TestCreateOffline(t *testing.T) {
	const tiers = "/apis/crd.projectcalico.org/v1/tiers"
	tier := func(name string) string {
		return `{"apiVersion": "crd.projectcalico.org/v1", "kind": "Tier", "metadata": {` + name + `}}`
	}
	const node = `{"apiVersion": "v1", "kind": "Node", "metadata": {"name": "n"}}`
	e := newEnv(t, knowsOffline)
	a, b := e.token("kube-system:a"), e.token("kube-system:b")
	e.api.put(unstructuredObj("crd.projectcalico.org/v1", "Tier", "", "default"))
	e.api.put(configMap("kube-system", "known", nil))
	e.expect(http.StatusOK, a, tiers)
	e.expect(http.StatusOK, a, configMaps+"/known")
	e.expect(http.StatusNotFound, a, configMaps+"/missing")
	e.expect(http.StatusOK, b, "/api/v1/namespaces/default/pods")
	e.api.put(&corev1.Node{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Node"}, ObjectMeta: metav1.ObjectMeta{Name: "n"}})
	if rec := e.kubelet(http.MethodGet, "/api/v1/nodes/n", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("get: %d %s", rec.Code, rec.Body)
	}
	e.tun.set(true)
	e.restart()
	for name, tc := range map[string]struct {
		token, path, body string
		want              int
	}{
		"listed":           {a, tiers, tier(`"name": "default"`), http.StatusConflict},
		"not in the list":  {a, tiers, tier(`"name": "other"`), http.StatusServiceUnavailable},
		"known missing":    {a, configMaps, `{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "missing"}}`, http.StatusServiceUnavailable},
		"generated name":   {a, tiers, tier(`"generateName": "default"`), http.StatusServiceUnavailable},
		"another identity": {b, tiers, tier(`"name": "default"`), http.StatusServiceUnavailable},
		"unreadable":       {a, tiers, "x", http.StatusServiceUnavailable},
		"subresource":      {a, tiers + "/default/status", tier(`"name": "default"`), http.StatusServiceUnavailable},
	} {
		resp, body := e.do(http.MethodPost, tc.token, tc.path, mediaJSON, strings.NewReader(tc.body), "Content-Type", mediaJSON)
		if resp.StatusCode != tc.want {
			t.Errorf("%s: %d %s", name, resp.StatusCode, body)
		}
	}
	// The kubelet would not register a Node again that was deleted meanwhile.
	if rec := e.kubelet(http.MethodPost, "/api/v1/nodes", "", strings.NewReader(node)); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("the kubelet's Node: %d %s", rec.Code, rec.Body)
	}
	// With client-go, in protobuf.
	_, err := e.clientsetOf(a, runtime.ContentTypeProtobuf, runtime.ContentTypeProtobuf).CoreV1().ConfigMaps("kube-system").
		Create(ctx(t), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "known"}}, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) || err.Error() != `configmaps "known" already exists` {
		t.Errorf("known: %v", err)
	}
}

func calicoPreset(c *Config) {
	var err error
	if c.OfflineWrites, err = offlinewrites.Read("../../../deploy/node/offline-writes.yaml"); err != nil {
		panic(err)
	}
}

// What Calico's CNI plugin and calico-node write of a pod and of the node, and exit if they cannot.
func TestCalicoAnnotationsOffline(t *testing.T) {
	const pods = "/api/v1/namespaces/default/pods/"
	e := newEnv(t, knowsOffline, calicoPreset)
	node, _ := Identity(kubeletUser).node()
	tok := e.token("kube-system:calico-node")
	here := pod("default", "here", node, nil)
	here.UID = "u1"
	here = e.api.put(here).(*corev1.Pod)
	e.api.put(pod("default", "elsewhere", "other", nil))
	n := &corev1.Node{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Node"}, ObjectMeta: metav1.ObjectMeta{Name: node,
		Annotations: map[string]string{"projectcalico.org/Interfaces": "old", "other": "x"}}}
	n = e.api.put(n).(*corev1.Node)
	other := n.DeepCopy()
	other.Name = "other"
	other = e.api.put(other).(*corev1.Node)
	for _, path := range []string{pods, "/api/v1/nodes/" + node, "/api/v1/nodes/other"} {
		e.expect(http.StatusOK, tok, strings.TrimSuffix(path, "/"))
	}
	e.tun.set(true)
	for name, tc := range map[string]struct {
		pod, patch string
		want       int
	}{
		"plugin adds": {"here", `{"metadata": {"uid": "u1", "annotations": {"cni.projectcalico.org/podIP": "10.0.0.1/32", "cni.projectcalico.org/podIPs": "10.0.0.1/32", "cni.projectcalico.org/containerID": "c"}}}`, http.StatusOK},
		"plugin deletes": {"here", `{"metadata": {"uid": "u1", "resourceVersion": "` + here.ResourceVersion +
			`", "annotations": {"cni.projectcalico.org/podIP": "", "cni.projectcalico.org/podIPs": ""}}}`, http.StatusOK},
		"another pod of the name": {"here", `{"metadata": {"uid": "u2", "annotations": {"cni.projectcalico.org/podIP": ""}}}`, http.StatusServiceUnavailable},
		"another version":         {"here", `{"metadata": {"resourceVersion": "1", "annotations": {"cni.projectcalico.org/podIP": ""}}}`, http.StatusServiceUnavailable},
		"another annotation":      {"here", `{"metadata": {"annotations": {"cni.projectcalico.org/podIP": "", "x": "y"}}}`, http.StatusServiceUnavailable},
		"a label":                 {"here", `{"metadata": {"annotations": {"cni.projectcalico.org/podIP": ""}, "labels": {"x": "y"}}}`, http.StatusServiceUnavailable},
		"a status":                {"here", `{"metadata": {"annotations": {"cni.projectcalico.org/podIP": ""}}, "status": {"phase": "Failed"}}`, http.StatusServiceUnavailable},
		"another node's pod":      {"elsewhere", `{"metadata": {"annotations": {"cni.projectcalico.org/podIP": ""}}}`, http.StatusServiceUnavailable},
		"unknown pod":             {"unknown", `{"metadata": {"annotations": {"cni.projectcalico.org/podIP": ""}}}`, http.StatusServiceUnavailable},
	} {
		resp, body := e.do(http.MethodPatch, tok, pods+tc.pod+"/status", mediaJSON, strings.NewReader(tc.patch),
			"Content-Type", string(types.StrategicMergePatchType))
		if resp.StatusCode != tc.want {
			t.Errorf("%s: %d %s", name, resp.StatusCode, body)
		}
		if name == "plugin adds" && !strings.Contains(string(body), "10.0.0.1/32") {
			t.Errorf("%s: answered %s", name, body)
		}
	}
	if body := e.expect(http.StatusOK, tok, pods+"here"); strings.Contains(string(body), "projectcalico") {
		t.Errorf("a write that nobody gets is shown: %s", body)
	}

	nodes := e.clientsetOf(tok, runtime.ContentTypeProtobuf, runtime.ContentTypeProtobuf).CoreV1().Nodes()
	for name, tc := range map[string]struct {
		change func(*corev1.Node)
		want   int
	}{
		"addresses":          {func(n *corev1.Node) { n.Annotations["projectcalico.org/Interfaces"] = "new" }, http.StatusOK},
		"WireGuard key":      {func(n *corev1.Node) { n.Annotations["projectcalico.org/WireguardPublicKey"] = "k" }, http.StatusServiceUnavailable},
		"spec":               {func(n *corev1.Node) { n.Spec.Unschedulable = true }, http.StatusServiceUnavailable},
		"another node":       {func(n *corev1.Node) { *n = *other }, http.StatusServiceUnavailable},
		"another annotation": {func(n *corev1.Node) { n.Annotations["other"] = "y" }, http.StatusServiceUnavailable},
		"a condition":        {func(n *corev1.Node) { n.Status.Conditions = []corev1.NodeCondition{{Type: "X"}} }, http.StatusServiceUnavailable},
	} {
		next := n.DeepCopy()
		tc.change(next)
		body, _ := json.Marshal(next)
		resp, answer := e.do(http.MethodPut, tok, "/api/v1/nodes/"+next.Name+"/status", mediaJSON, bytes.NewReader(body), "Content-Type", mediaJSON)
		if resp.StatusCode != tc.want || (tc.want == http.StatusOK && !strings.Contains(string(answer), `"new"`)) {
			t.Errorf("%s: %d %s", name, resp.StatusCode, answer)
		}
	}
	patch := `{"metadata": {"annotations": {"cni.projectcalico.org/podIP": ""}}}`
	if rec := e.kubelet(http.MethodPatch, pods+"here/status", "", strings.NewReader(patch)); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("the kubelet: %d %s", rec.Code, rec.Body)
	}
	if have, err := nodes.Get(ctx(t), node, metav1.GetOptions{}); err != nil || have.Annotations["projectcalico.org/Interfaces"] != "old" {
		t.Errorf("calico-node would not write it again: %v %v", have, err)
	}
	if n := len(e.api.requests(http.MethodPatch, "")) + len(e.api.requests(http.MethodPut, "")); n != 0 {
		t.Errorf("%d writes went upstream", n)
	}
}

// Another component may write its annotations in another form.
func TestFormsOfOfflineWrites(t *testing.T) {
	e := newEnv(t, knowsOffline, func(c *Config) {
		c.OfflineWrites = offlinewrites.Preset{NodeAnnotations: []string{"a.example/x"}, PodAnnotations: []string{"a.example/x"}}
	})
	node, _ := Identity(kubeletUser).node()
	tok := e.token("kube-system:a")
	e.api.put(pod("default", "here", node, nil))
	e.api.put(&corev1.Node{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Node"}, ObjectMeta: metav1.ObjectMeta{Name: node}})
	const podPath = "/api/v1/namespaces/default/pods/here"
	nodePath := "/api/v1/nodes/" + node
	e.expect(http.StatusOK, tok, podPath)
	e.expect(http.StatusOK, tok, nodePath)
	e.tun.set(true)
	const merge = `{"metadata": {"annotations": {"a.example/x": "1"}}}`
	for _, w := range []struct {
		contentType types.PatchType
		body        string
		want        int
	}{
		{types.StrategicMergePatchType, merge, http.StatusOK},
		{types.MergePatchType, merge, http.StatusOK},
		{types.JSONPatchType, `[{"op": "add", "path": "/metadata/annotations", "value": {"a.example/x": "1"}}]`, http.StatusOK},
		{types.ApplyYAMLPatchType, merge, http.StatusServiceUnavailable},
		{types.MergePatchType, `{"metadata": {"annotations": {"a.example/x": "1"}, "labels": {"x": "y"}}}`, http.StatusServiceUnavailable},
		{types.MergePatchType + "; charset=utf-8", merge, http.StatusOK},
		{types.MergePatchType, `{"metadata": {"annotations": {"a.example/x": "1"}}, "spec": {"ofALaterVersion": 1}}`, http.StatusServiceUnavailable},
		{types.MergePatchType, `{"kind": "Secret", "metadata": {"annotations": {"a.example/x": "1"}}}`, http.StatusServiceUnavailable},
		{types.MergePatchType, `null`, http.StatusServiceUnavailable},
		{types.JSONPatchType, `[{"op": "add", "path": "/metadata/labels", "value": {"x": "y"}}]`, http.StatusServiceUnavailable},
		{types.JSONPatchType, `[{"op": "copy", "from": "/metadata", "path": "/metadata/annotations"}]`, http.StatusServiceUnavailable},
		{types.JSONPatchType, `[{"op": "replace", "path": ""}]`, http.StatusServiceUnavailable},
		{types.JSONPatchType, `[{"op": "replace", "path": "/metadata/annotations"}]`, http.StatusServiceUnavailable},
		{types.JSONPatchType, `[{"op": "remove", "path": "/metadata/annotations"}, {"op": "add", "path": "/metadata/annotations/x", "value": "1"}]`, http.StatusServiceUnavailable},
		{types.JSONPatchType, `[null]`, http.StatusServiceUnavailable},
		{types.JSONPatchType, `[`, http.StatusServiceUnavailable},
	} {
		for _, path := range []string{podPath, podPath + "/status", nodePath, nodePath + "/status"} {
			resp, body := e.do(http.MethodPatch, tok, path, mediaJSON, strings.NewReader(w.body), "Content-Type", string(w.contentType))
			if resp.StatusCode != w.want || (w.want == http.StatusOK && !strings.Contains(string(body), `"a.example/x":"1"`)) {
				t.Errorf("%s of %s: %d %s", w.contentType, path, resp.StatusCode, body)
			}
		}
	}
	for body, want := range map[string]int{
		`{"apiVersion": "v1", "kind": "Node", "metadata": {"name": "` + node + `", "annotations": {"a.example/x": "1"}}}`: http.StatusOK,
		`{"metadata": {"name": "` + node + `", "resourceVersion": "1", "annotations": {"a.example/x": "1"}}}`:             http.StatusServiceUnavailable,
		`{"metadata": {"name": "` + node + `", "annotations": {"a.example/x": "1"}}, "ofALaterVersion": 1}`:               http.StatusServiceUnavailable,
	} {
		if resp, answer := e.do(http.MethodPut, tok, nodePath, mediaJSON, strings.NewReader(body), "Content-Type", mediaJSON); resp.StatusCode != want {
			t.Errorf("update %s: %d %s", body, resp.StatusCode, answer)
		}
	}
	update := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node, Annotations: map[string]string{"a.example/x": "1"}}}
	if n, err := e.clientsetOf(tok, runtime.ContentTypeProtobuf, runtime.ContentTypeProtobuf).CoreV1().Nodes().Update(ctx(t), update, metav1.UpdateOptions{}); err != nil || n.Annotations["a.example/x"] != "1" {
		t.Errorf("protobuf: %v %v", n, err)
	}
	if resp, _ := e.do(http.MethodPatch, tok, podPath+"/resize", mediaJSON, strings.NewReader(merge), "Content-Type", string(types.MergePatchType)); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("another subresource: %d", resp.StatusCode)
	}
}

// Without a preset no write is answered as done.
func TestNoAnnotationsOffline(t *testing.T) {
	e := newEnv(t, knowsOffline)
	node, _ := Identity(kubeletUser).node()
	tok := e.token("kube-system:calico-node")
	e.api.put(pod("default", "here", node, nil))
	n := &corev1.Node{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Node"}, ObjectMeta: metav1.ObjectMeta{Name: node}}
	n = e.api.put(n).(*corev1.Node)
	e.expect(http.StatusOK, tok, "/api/v1/namespaces/default/pods")
	e.expect(http.StatusOK, tok, "/api/v1/nodes/"+node)
	e.tun.set(true)
	n = n.DeepCopy()
	n.Annotations = map[string]string{"projectcalico.org/Interfaces": "new"}
	update, _ := json.Marshal(n)
	for _, w := range []struct{ method, path, contentType, body string }{
		{http.MethodPatch, "/api/v1/namespaces/default/pods/here/status", string(types.StrategicMergePatchType),
			`{"metadata": {"annotations": {"cni.projectcalico.org/podIP": ""}}}`},
		{http.MethodPut, "/api/v1/nodes/" + node + "/status", mediaJSON, string(update)},
	} {
		if resp, body := e.do(w.method, tok, w.path, mediaJSON, strings.NewReader(w.body), "Content-Type", w.contentType); resp.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("%s: %d %s", w.path, resp.StatusCode, body)
		}
	}
}

// A client that finds no object and creates it asks for it again when it starts offline.
func TestCreatedObjectOffline(t *testing.T) {
	const path = configMaps + "/own"
	e := newEnv(t, knowsOffline)
	tok := e.token("kube-system:a")
	write := func(method, path, body string) {
		t.Helper()
		if resp, answer := e.do(method, tok, path, mediaJSON, strings.NewReader(body)); resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, answer)
		}
	}
	offline := func(code int, paths ...string) {
		t.Helper()
		e.tun.set(true)
		for _, p := range paths {
			e.expect(code, tok, p)
		}
		e.tun.set(false)
	}
	e.expect(http.StatusNotFound, tok, path)
	e.expect(http.StatusNotFound, tok, kubeadmConfig)
	e.api.put(configMap("kube-system", "own", nil)) // the fake one creates nothing itself
	write(http.MethodPost, configMaps+"?dryRun=All", "{}")
	offline(http.StatusNotFound, path, kubeadmConfig)
	write(http.MethodPost, configMaps, "{}")
	offline(http.StatusOK, path)
	offline(http.StatusNotFound, kubeadmConfig) // it is another
	write(http.MethodDelete, path, "")
	offline(http.StatusServiceUnavailable, path)
}

// The answer to a create comes after a later version of the object.
func TestCreatedObjectIsOlder(t *testing.T) {
	e := newEnv(t)
	sel := selector{Get: true, Version: "v1", Resource: "configmaps", Namespace: "ns", Name: "x"}
	at := func(rv string) runtime.Object {
		cm := configMap("ns", "x", nil)
		cm.ResourceVersion = rv
		return cm
	}
	for _, rv := range []string{"11", "10"} {
		if err := e.cache.storeRead(userA, sel, at(rv), 0); err != nil {
			t.Fatal(err)
		}
	}
	if m, err := e.store.meta(userA, sel.key()); err != nil || m.RV != 11 {
		t.Errorf("%+v %v", m, err)
	}
}

// Felix waits for an answer to each of its lists, one of them of an API that few clusters have.
func TestListOfNoAPIOffline(t *testing.T) {
	const list = "/apis/kubevirt.io/v1/virtualmachineinstancemigrations"
	clk := clocktesting.NewFakePassiveClock(time.Now())
	e := newEnv(t, knowsOffline, func(c *Config) { c.Retention, c.Now = 10*time.Hour, clk.Now })
	const userB = "system:serviceaccount:kube-system:b"
	a, b := jwt(map[string]any{"sub": userA}), jwt(map[string]any{"sub": userB})
	e.accept(a, userA)
	e.accept(b, userB)
	e.expect(http.StatusNotFound, a, list+"?limit=500&resourceVersion=0")
	e.restart()
	e.expect(http.StatusOK, a, "/api/v1/namespaces/default/pods") // the client is still there
	for range 2 {
		e.passOnline(clk, 11*time.Hour)
		e.cache.prune(e.cache.ctx)
	}
	e.tun.set(true)
	e.expect(http.StatusNotFound, a, list)
	e.expect(http.StatusNotFound, a, list+"?labelSelector=x")
	e.expect(http.StatusServiceUnavailable, a, list+"/one")
	e.expect(http.StatusServiceUnavailable, a, "/apis/kubevirt.io/v1/others")
	e.expect(http.StatusServiceUnavailable, b, list)
}

// A proxy on the way may have no such path, or the client has other signs of the API.
func TestListOfNoAPIIsNotBelieved(t *testing.T) {
	const tiers, res = "/apis/crd.projectcalico.org/v1/tiers", "crd.projectcalico.org/v1/tiers"
	for name, learn := range map[string]func(e *env, tok string){
		"no Audit-Id": func(e *env, tok string) {
			e.api.unaudited.Store(true)
			e.expect(http.StatusNotFound, tok, tiers)
		},
		"no such object": func(e *env, tok string) {
			e.expect(http.StatusNotFound, tok, tiers)
			e.api.unserve(res, false)
			e.expect(http.StatusNotFound, tok, tiers+"/x")
		},
		"own delete": func(e *env, tok string) {
			e.expect(http.StatusNotFound, tok, tiers)
			e.api.unserve(res, false)
			e.api.put(unstructuredObj("crd.projectcalico.org/v1", "Tier", "", "x"))
			e.expect(http.StatusOK, tok, tiers+"/x")
			if resp, body := e.do(http.MethodDelete, tok, tiers+"/x", mediaJSON, nil); resp.StatusCode != http.StatusOK {
				e.t.Fatalf("delete: %d %s", resp.StatusCode, body)
			}
		},
		"forbidden since": func(e *env, tok string) {
			e.expect(http.StatusNotFound, tok, tiers)
			e.api.unserve(res, false)
			e.api.denyFor(userA, "list", res)
			e.expect(http.StatusForbidden, tok, tiers)
		},
		"own create": func(e *env, tok string) {
			e.expect(http.StatusNotFound, tok, tiers)
			e.api.unserve(res, false)
			e.api.put(unstructuredObj("crd.projectcalico.org/v1", "Tier", "", "default"))
			if resp, body := e.do(http.MethodPost, tok, tiers, mediaJSON, strings.NewReader("{}")); resp.StatusCode != http.StatusOK {
				e.t.Fatalf("create: %d %s", resp.StatusCode, body)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, knowsOffline)
			tok := e.token("kube-system:a")
			e.api.unserve(res, true)
			learn(e, tok)
			e.tun.set(true)
			e.expect(http.StatusServiceUnavailable, tok, tiers)
		})
	}
}

// Once a client has seen objects of the API, it is not told that there is none.
func TestListOfNoAPIAppears(t *testing.T) {
	const tiers = "/apis/crd.projectcalico.org/v1/tiers"
	e := newEnv(t, knowsOffline)
	tok := e.token("kube-system:a")
	e.api.unserve("crd.projectcalico.org/v1/tiers", true)
	e.expect(http.StatusNotFound, tok, tiers)
	e.expect(http.StatusNotFound, tok, tiers+"?labelSelector=x")
	e.api.unserve("crd.projectcalico.org/v1/tiers", false)
	e.expect(http.StatusOK, tok, tiers+"?labelSelector=x")
	e.tun.set(true)
	e.expect(http.StatusServiceUnavailable, tok, tiers)
	e.expect(http.StatusOK, tok, tiers+"?labelSelector=x")
	e.tun.set(false)
	e.expect(http.StatusOK, tok, tiers)
	e.tun.set(true)
	e.expect(http.StatusOK, tok, tiers)
}

// The object exists though the tunnel broke within the answer.
func TestCreatedAnswerBreaksOff(t *testing.T) {
	const path = configMaps + "/own"
	e := newEnv(t, knowsOffline)
	tok := e.token("kube-system:a")
	e.expect(http.StatusNotFound, tok, path)
	r := httptest.NewRequest(http.MethodPost, configMaps, nil)
	r = r.WithContext(context.WithValue(r.Context(), clientKey{}, &client{id: userA}))
	resp := &http.Response{StatusCode: http.StatusCreated, Request: r, Body: io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))}
	if err := e.cache.noteWritten(resp); err == nil {
		t.Error("no error")
	}
	e.tun.set(true)
	e.expect(http.StatusServiceUnavailable, tok, path)
}

// A list's set outlives its API, and no other mark goes for it.
func TestMarkMissingKeepsSets(t *testing.T) {
	e := newEnv(t)
	for i := range maxMissing {
		sel := selector{Get: true, Version: "v1", Resource: "configmaps", Namespace: "ns", Name: fmt.Sprint(i)}
		if err := e.store.markMissing(userA, sel, 0, false, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	tok := e.token("kube-system:a")
	e.expect(http.StatusOK, tok, "/api/v1/namespaces/default/pods")
	list := selector{Version: "v1", Resource: "pods", Namespace: "default"}
	if err := e.store.markMissing(userA, list, 0, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	if m, err := e.store.meta(userA, list.key()); err != nil || !m.stored() {
		t.Errorf("the set: %+v %v", m, err)
	}
	first := selector{Get: true, Version: "v1", Resource: "configmaps", Namespace: "ns", Name: "0"}
	if m, err := e.store.meta(userA, first.key()); err != nil || !m.Missing {
		t.Errorf("a mark: %+v %v", m, err)
	}
}
