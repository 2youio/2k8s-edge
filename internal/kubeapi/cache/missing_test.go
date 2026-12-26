package cache

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clocktesting "k8s.io/utils/clock/testing"
)

const kubeadmConfig = configMaps + "/kubeadm-config"

func TestMissingObjectOffline(t *testing.T) {
	e := newEnv(t)
	a, b := e.token("kube-system:a"), e.token("kube-system:b")
	e.expect(http.StatusNotFound, a, kubeadmConfig)
	e.tun.set(true)
	e.restart()
	_, err := e.clientset(a).CoreV1().ConfigMaps("kube-system").Get(ctx(t), "kubeadm-config", metav1.GetOptions{})
	if !apierrors.IsNotFound(err) || err.Error() != `configmaps "kubeadm-config" not found` {
		t.Fatalf("offline: %v", err)
	}
	e.expect(http.StatusServiceUnavailable, a, configMaps+"/other")
	e.expect(http.StatusServiceUnavailable, a, "/api/v1/namespaces/default/configmaps/kubeadm-config")
	e.expect(http.StatusServiceUnavailable, a, configMaps)
	e.expect(http.StatusServiceUnavailable, b, kubeadmConfig)
}

// The object is created later, and the client learns of it in one way or another.
func TestMissingObjectAppears(t *testing.T) {
	const labelled = configMaps + "?labelSelector=app%3Dx"
	object := configMap("kube-system", "kubeadm-config", nil)
	object.Labels = map[string]string{"app": "x"}
	for name, tc := range map[string]struct {
		learn func(e *env, tok string)
		want  int
	}{
		"get":  {func(e *env, tok string) { e.api.put(object); e.expect(http.StatusOK, tok, kubeadmConfig) }, http.StatusOK},
		"list": {func(e *env, tok string) { e.api.put(object); e.expect(http.StatusOK, tok, labelled) }, http.StatusOK},
		"watch": {func(e *env, tok string) {
			w := e.watch(tok, labelled+"&watch=1")
			e.waitWatches(1)
			e.api.put(object)
			w.next()
		}, http.StatusOK},
		"no longer in the list": {func(e *env, tok string) {
			e.api.put(object)
			e.expect(http.StatusOK, tok, labelled)
			e.api.put(configMap("kube-system", "kubeadm-config", nil))
			e.expect(http.StatusOK, tok, labelled)
		}, http.StatusServiceUnavailable},
		"own create": {func(e *env, tok string) {
			e.api.put(object)
			if resp, body := e.do(http.MethodPost, tok, configMaps, mediaJSON, strings.NewReader("{}")); resp.StatusCode != http.StatusOK {
				e.t.Fatalf("create: %d %s", resp.StatusCode, body)
			}
		}, http.StatusServiceUnavailable},
		"own apply": {func(e *env, tok string) {
			e.api.put(object)
			if resp, body := e.do(http.MethodPatch, tok, kubeadmConfig, mediaJSON, strings.NewReader("{}")); resp.StatusCode != http.StatusOK {
				e.t.Fatalf("apply: %d %s", resp.StatusCode, body)
			}
		}, http.StatusServiceUnavailable},
		"create elsewhere": {func(e *env, tok string) {
			e.api.put(pod("kube-system", "p", "", nil))
			if resp, body := e.do(http.MethodPost, tok, "/api/v1/namespaces/kube-system/pods", mediaJSON, strings.NewReader("{}")); resp.StatusCode != http.StatusOK {
				e.t.Fatalf("create: %d %s", resp.StatusCode, body)
			}
		}, http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			tok := e.token("kube-system:a")
			e.expect(http.StatusNotFound, tok, kubeadmConfig)
			tc.learn(e, tok)
			e.tun.set(true)
			e.expect(tc.want, tok, kubeadmConfig)
		})
	}
}

// A get that may be answered from an older state does not tell that there is no object.
func TestMissingInAnOlderState(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.expect(http.StatusNotFound, tok, kubeadmConfig+"?resourceVersion=0")
	e.tun.set(true)
	e.expect(http.StatusServiceUnavailable, tok, kubeadmConfig)
	e.tun.set(false)
	e.expect(http.StatusNotFound, tok, kubeadmConfig)
	e.expect(http.StatusNotFound, tok, kubeadmConfig+"?resourceVersion=0")
	e.tun.set(true)
	e.expect(http.StatusNotFound, tok, kubeadmConfig)
}

func TestMissing(t *testing.T) {
	get := selector{Get: true, Group: "g", Version: "v1", Resource: "things", Namespace: "ns", Name: "one"}
	things := schema.GroupResource{Group: "g", Resource: "things"}
	status := get
	status.Subresource = "status"
	list := selector{Group: "g", Version: "v1", Resource: "things"}
	for name, tc := range map[string]struct {
		sel  selector
		err  error
		want bool
	}{
		"object":           {get, apierrors.NewNotFound(things, "one"), true},
		"another object":   {get, apierrors.NewNotFound(things, "two"), false},
		"another resource": {get, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "one"), false},
		"unknown resource": {get, apierrors.NewGenericServerResponse(http.StatusNotFound, "get", things, "", "", 0, false), false},
		"unknown path":     {get, apierrors.NewGenericServerResponse(http.StatusNotFound, "get", schema.GroupResource{}, "", "404 page not found", 0, true), false},
		"no status path":   {status, apierrors.NewNotFound(things, "one"), false},
		"list":             {list, apierrors.NewNotFound(things, ""), false},
		"forbidden":        {get, apierrors.NewForbidden(things, "one", errors.New("no")), false},
		"offline":          {get, errOffline{errors.New("tunnel down")}, false},
	} {
		if got := missing(tc.sel, tc.err); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestMissingIsBounded(t *testing.T) {
	s := openTestStore(t)
	name := func(i int) selector {
		return selector{Get: true, Version: "v1", Resource: "configmaps", Namespace: "ns", Name: strconv.Itoa(i)}
	}
	start := time.Now()
	for i := range maxMissing + 2 {
		if err := s.markMissing("id", name(i), start.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
		if i == maxMissing-1 { // the first is used again
			if err := s.touch("id", name(0).key(), start.Add(time.Hour), 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	if ms, err := s.metas("id"); err != nil || len(ms) != maxMissing {
		t.Fatalf("%d marks, %v", len(ms), err)
	}
	for i, want := range map[int]bool{0: true, 1: false, 2: false, 3: true, maxMissing + 1: true} {
		if m, err := s.meta("id", name(i).key()); err != nil || m.Missing != want {
			t.Errorf("%d: %+v %v", i, m, err)
		}
	}
}

// calico-node asks only when it starts, which may be long before the next reboot.
func TestPruneAsksForTheMissingAgain(t *testing.T) {
	clk := clocktesting.NewFakePassiveClock(time.Now())
	e := newEnv(t, func(c *Config) { c.Retention, c.Now = 10*time.Hour, clk.Now })
	tok := jwt(map[string]any{"sub": userA})
	e.accept(tok, userA)
	gone := jwt(map[string]any{"sub": "system:serviceaccount:kube-system:gone"})
	e.accept(gone, "system:serviceaccount:kube-system:gone")
	e.expect(http.StatusNotFound, tok, kubeadmConfig)
	e.expect(http.StatusNotFound, tok, configMaps+"/created")
	e.expect(http.StatusNotFound, gone, kubeadmConfig)
	e.restart()
	e.expect(http.StatusOK, tok, "/api/v1/namespaces/default/pods") // the client is still there
	e.api.put(configMap("kube-system", "created", nil))
	for range 3 {
		e.passOnline(clk, 11*time.Hour)
		e.cache.prune(e.cache.ctx)
	}
	e.tun.set(true)
	e.expect(http.StatusNotFound, tok, kubeadmConfig)
	e.expect(http.StatusServiceUnavailable, gone, kubeadmConfig)
	e.expect(http.StatusOK, tok, configMaps+"/created")
}
