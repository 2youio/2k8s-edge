package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

func TestHealthFollowsTheCache(t *testing.T) {
	store, err := cache.OpenStore(filepath.Join(t.TempDir(), "cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	var cert *tls.Certificate
	certErr := error(fs.ErrNotExist)
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	load := func() (*tls.Certificate, error) { return cert, certErr }
	certs := []expiring{kubeletExpiry(load), podsExpiry(func() (*tls.Certificate, error) { return nil, errors.New("none") })}
	h := withMetrics(withHealth(next, store, tunnel.NewClient(tunnel.ClientConfig{}), certs), certs)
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
	if code, body := ask(metricsPath); code != http.StatusOK || strings.Contains(body, "edge_kube_api") {
		t.Errorf("metrics without a certificate: %d %s", code, body)
	}
	want := regexp.MustCompile(`^\[\+\]cache ok\n\[-\]tunnel down for \d+s \(does not fail the check\)\n\[-\]kubelet certificate missing \(does not fail the check\)\n\[-\]certificate for pods unusable \(does not fail the check\)\nreadyz check passed\n$`)
	if code, body := ask("/readyz?verbose"); code != http.StatusOK || !want.MatchString(body) {
		t.Errorf("verbose: %d %s", code, body)
	}
	end := time.Now().Add(40*24*time.Hour + time.Minute).Truncate(time.Second)
	cert, certErr = &tls.Certificate{Leaf: &x509.Certificate{NotAfter: end}}, nil
	line := "[+]kubelet certificate ok until " + end.UTC().Format(time.RFC3339) + "\n"
	if code, body := ask("/livez?verbose"); code != http.StatusOK || !strings.Contains(body, line) {
		t.Errorf("%d %s, want %s", code, body, line)
	}
	if _, body := ask(metricsPath); !strings.Contains(body, "edge_kube_api_kubelet_certificate_expiration_timestamp_seconds "+
		strconv.FormatFloat(float64(end.Unix()), 'g', -1, 64)+"\n") {
		t.Error(body)
	}
	cert.Leaf.NotAfter = time.Now().Add(-time.Hour)
	if code, body := ask("/readyz?verbose"); code != http.StatusOK || !strings.Contains(body, "[-]kubelet certificate expired at ") {
		t.Errorf("expired: %d %s", code, body)
	}
	certErr = errors.New("x")
	if code, body := ask("/readyz?verbose"); code != http.StatusOK || !strings.Contains(body, "[-]kubelet certificate unusable") {
		t.Errorf("unusable: %d %s", code, body)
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
