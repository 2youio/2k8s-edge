package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

func TestHealthFollowsTheCache(t *testing.T) {
	store, err := cache.OpenStore(filepath.Join(t.TempDir(), "cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	h := withHealth(next, store, tunnel.NewClient(tunnel.ClientConfig{}))
	ask := func(path string) (int, string) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w.Code, w.Body.String()
	}
	for _, p := range []string{"/healthz", "/livez", "/readyz"} {
		if code, body := ask(p); code != http.StatusOK || body != "ok" {
			t.Errorf("%s: %d %s", p, code, body)
		}
	}
	want := regexp.MustCompile(`^\[\+\]cache ok\n\[-\]tunnel down for \d+s \(does not fail the check\)\nreadyz check passed\n$`)
	if code, body := ask("/readyz?verbose"); code != http.StatusOK || !want.MatchString(body) {
		t.Errorf("verbose: %d %s", code, body)
	}
	if code, _ := ask("/livez/ping"); code != http.StatusTeapot {
		t.Errorf("another path: %d", code)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if code, body := ask("/readyz"); code != http.StatusInternalServerError || !strings.Contains(body, "[-]cache failed: ") {
		t.Errorf("without a store: %d %s", code, body)
	}
}
