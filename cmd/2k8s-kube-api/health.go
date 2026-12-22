package main

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// withHealth answers /healthz, /livez and /readyz, in the apiserver's format and to
// anyone, the metrics at metricsPath, and leaves all else to next. The tunnel and the kubelet's
// certificate are shown but fail nothing: the node works without them.
func withHealth(next http.Handler, store *cache.Store, tun *tunnel.Client, kubelet certLoader) http.Handler {
	metrics := metricsHandler(kubelet)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz", "/livez", "/readyz":
		case metricsPath:
			metrics.ServeHTTP(w, r)
			return
		default:
			next.ServeHTTP(w, r)
			return
		}
		var out strings.Builder
		result, code := "passed", http.StatusOK
		if err := store.Ping(); err != nil {
			fmt.Fprintf(&out, "[-]cache failed: %v\n", err)
			result, code = "failed", http.StatusInternalServerError
		} else {
			out.WriteString("[+]cache ok\n")
		}
		if d := tun.DownFor(); d > 0 {
			fmt.Fprintf(&out, "[-]tunnel down for %s (does not fail the check)\n", d.Round(time.Second))
		} else {
			out.WriteString("[+]tunnel ok\n")
		}
		out.WriteString(certHealth(kubelet))
		fmt.Fprintf(&out, "%s check %s\n", r.URL.Path[1:], result)
		body := out.String()
		if code == http.StatusOK && !r.URL.Query().Has("verbose") {
			body = "ok"
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	})
}

// certHealth is the line on the kubelet's certificate, whose end is that of a node's time offline.
func certHealth(load certLoader) string {
	c, err := load()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "[-]kubelet certificate missing (does not fail the check)\n"
	case err != nil:
		return "[-]kubelet certificate unreadable (does not fail the check)\n"
	}
	end := c.Leaf.NotAfter.UTC().Format(time.RFC3339)
	if time.Now().After(c.Leaf.NotAfter) {
		return "[-]kubelet certificate expired at " + end + " (does not fail the check)\n"
	}
	return "[+]kubelet certificate ok until " + end + "\n"
}

// noCache asks the local listener for the apiserver's own answer, not a stored one.
type noCache struct{ http.RoundTripper }

func (t noCache) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Cache-Control", "no-cache")
	return t.RoundTripper.RoundTrip(r)
}
