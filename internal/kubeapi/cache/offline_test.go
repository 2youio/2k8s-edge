package cache

import (
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/2youio/2k8s-edge/internal/kubeapi/satoken"
	"github.com/2youio/2k8s-edge/internal/kubeapi/satoken/satokentest"
)

func (e *env) waitKeys() {
	e.t.Helper()
	waitFor(e.t, 5*time.Second, "the cluster's keys", func() bool {
		e.cache.keys.mu.Lock()
		defer e.cache.keys.mu.Unlock()
		return e.cache.keys.keys != nil
	})
}

func TestTokenNeverSeenOffline(t *testing.T) {
	e := newEnv(t)
	e.api.put(configMap("kube-system", "one", nil))
	e.expect(http.StatusOK, e.token("kube-system:a"), configMaps)
	e.waitKeys()
	e.tun.set(true)
	exp := time.Now().Add(time.Hour)
	fresh := e.api.issuer.Token(userA, exp)
	ofB := e.api.issuer.Token("system:serviceaccount:kube-system:b", exp)
	expired := e.api.issuer.Token(userA, time.Now().Add(-time.Second))
	e.api.issuer.Rotate()
	for _, tc := range []struct {
		name, token string
		want        int
	}{
		{"valid", fresh, http.StatusOK},
		{"another ServiceAccount's cache", ofB, http.StatusServiceUnavailable},
		{"expired", expired, http.StatusUnauthorized},
		{"foreign cluster", satokentest.New(t).Token(userA, exp), http.StatusUnauthorized},
		{"key newer than the cached ones", e.api.issuer.Token(userA, exp), http.StatusServiceUnavailable},
		{"opaque", "abcdef.0123456789abcdef", http.StatusServiceUnavailable},
	} {
		for range 2 {
			e.expect(tc.want, tc.token, configMaps)
		}
		if w := e.watch(tc.token, configMaps+"?watch=1"); w.resp.StatusCode != tc.want {
			t.Errorf("%s: watch %d, want %d", tc.name, w.resp.StatusCode, tc.want)
		}
	}
	e.restart()
	e.expect(http.StatusOK, fresh, configMaps)

	if rec, _ := e.store.token(e.cache.credential(userA).tokenHash); rec.Identity != "" {
		t.Error("stored as accepted by the apiserver")
	}
	// Back online its token keeps the watch going, though the apiserver was never asked about it.
	e.accept(fresh, userA)
	w := e.watch(fresh, configMaps+"?watch=1")
	w.next()
	e.tun.set(false)
	e.api.put(configMap("kube-system", "two", nil))
	if ev := w.next(); eventMeta(t, ev).Name != "two" {
		t.Fatalf("event %+v", ev)
	}
}

func TestAudiencesAreLearned(t *testing.T) {
	e := newEnv(t)
	e.api.put(configMap("kube-system", "one", nil))
	e.expect(http.StatusOK, e.token("kube-system:a"), configMaps)
	e.waitKeys()
	other := func() string { return e.api.issuer.Token(userA, time.Now().Add(time.Hour), "k8s") }
	e.cache.noteAudiences([]string{"api", "k8s"})
	e.tun.set(true)
	e.expect(http.StatusOK, other(), configMaps)
	e.expect(http.StatusUnauthorized, e.api.issuer.Token(userA, time.Now().Add(time.Hour)), configMaps)
	e.restart()
	e.expect(http.StatusOK, other(), configMaps)
	e.stop()
	e.cache.noteAudiences([]string{"new"}) // the store is closed
	if got := e.cache.keys.audiences; slices.Contains(got, "new") {
		t.Fatalf("%q taken for stored", got)
	}
}

func TestRefusedTokenIsNoGoodOffline(t *testing.T) {
	e := newEnv(t)
	e.api.put(configMap("kube-system", "one", nil))
	e.expect(http.StatusOK, e.token("kube-system:a"), configMaps)
	e.waitKeys()
	tok := e.api.issuer.Token(userA, time.Now().Add(time.Hour))
	e.expect(http.StatusUnauthorized, tok, configMaps) // its pod is gone
	e.restart()
	e.tun.set(true)
	e.expect(http.StatusUnauthorized, tok, configMaps)
	e.tun.set(false)
	e.accept(tok, userA)
	e.expect(http.StatusOK, tok, configMaps)
	e.tun.set(true)
	e.expect(http.StatusOK, tok, configMaps)
}

func TestKeysFollowARotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newPipeEnv(t)
		defer e.stop()
		time.Sleep(time.Minute)
		reads := func() int { return len(e.api.requests(http.MethodGet, satoken.KeysPath)) }
		if n := reads(); n != 1 {
			t.Fatalf("keys read %d times", n)
		}
		e.api.issuer.Rotate()
		e.token("kube-system:a") // an unsigned one says nothing of a key
		tok := e.api.issuer.Token(userA, time.Now().Add(time.Hour))
		e.accept(tok, userA)
		e.expect(http.StatusOK, tok, configMaps)
		synctest.Wait()
		if n := reads(); n != 2 {
			t.Fatalf("keys read %d times after a token of a new key", n)
		}
		e.tun.set(true)
		e.expect(http.StatusOK, e.api.issuer.Token(userA, time.Now().Add(time.Hour)), configMaps)
		e.tun.set(false)

		n := reads()
		time.Sleep(10 * time.Hour)
		if got := reads() - n; got < 7 || got > 12 {
			t.Fatalf("keys read %d times in 10 hours", got)
		}
	})
}
