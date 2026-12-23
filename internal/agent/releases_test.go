package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

const kubeletPath = "/kubelet-v1.34.2/kubelet-v1.34.2-linux-arm64"

var (
	kubeletArt = Artifact{Kubelet, "v1.34.2"}
	binary     = bytes.Repeat([]byte("kubelet v1.34.2 "), 1<<14)
	binarySum  = sum(binary)
)

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// mirror is an HTTPS server of releases.
type mirror struct {
	*httptest.Server
	mu     sync.Mutex
	files  map[string][]byte
	first  []http.HandlerFunc // answer the first requests, one each
	ranges []string           // the Range of each request
}

func newMirror(t *testing.T, first ...http.HandlerFunc) *mirror {
	m := &mirror{files: map[string][]byte{kubeletPath: binary}, first: first}
	m.Server = httptest.NewTLSServer(m)
	t.Cleanup(m.Close)
	return m
}

func (m *mirror) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.ranges = append(m.ranges, r.Header.Get("Range"))
	b, ok := m.files[r.URL.Path]
	var h http.HandlerFunc
	if len(m.first) > 0 {
		h, m.first = m.first[0], m.first[1:]
	}
	m.mu.Unlock()
	switch {
	case h != nil:
		h(w, r)
	case !ok:
		http.NotFound(w, r)
	default:
		w.Header().Set("ETag", `"1"`)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
	}
}

func (m *mirror) requests() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.ranges)
}

func artifacts(data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ConfigNamespace, Name: ArtifactsName}, Data: data}
}

// releases returns a Releases that trusts the mirror and does not wait long.
func (m *mirror) releases(t *testing.T, c client.Reader) *Releases {
	t.Helper()
	u, err := ParseReleasesURL(m.URL)
	if err != nil {
		t.Fatal(err)
	}
	r := NewReleases(c, u)
	r.Arch, r.Stall, r.Backoff = "arm64", 200*time.Millisecond, tunnel.Backoff{Min: time.Millisecond, Max: 5 * time.Millisecond}
	r.HTTP.Transport.(*http.Transport).TLSClientConfig = m.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	return r
}

func (m *mirror) get(t *testing.T) ([]byte, error) {
	t.Helper()
	return read(t.Context(), m.releases(t, nil))
}

func read(ctx context.Context, r *Releases) ([]byte, error) {
	body, err := r.Fetch(ctx, kubeletArt)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return io.ReadAll(body)
}

// half sends the first half of the binary, and then does what end does.
func half(end func(r *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"1"`)
		w.Header().Set("Content-Length", fmt.Sprint(len(binary)))
		_, _ = w.Write(binary[:len(binary)/2])
		w.(http.Flusher).Flush()
		end(r)
	}
}

func breakOff(*http.Request) { panic(http.ErrAbortHandler) }
func hang(r *http.Request)   { <-r.Context().Done() }

func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

func redirect(to string) http.HandlerFunc {
	return http.RedirectHandler(to, http.StatusFound).ServeHTTP
}

// again answers more requests than a download makes.
func again(h http.HandlerFunc) []http.HandlerFunc {
	return slices.Repeat([]http.HandlerFunc{h}, 2*max(fetchTries, maxRedirects))
}

func TestDownload(t *testing.T) {
	resumed := fmt.Sprintf("bytes=%d-", len(binary)/2)
	for name, tc := range map[string]struct {
		first []http.HandlerFunc
		last  string // the Range of the last request
		tries int
	}{
		"good":              {nil, "", 1},
		"truncated":         {[]http.HandlerFunc{half(breakOff)}, resumed, 2},
		"stalled":           {[]http.HandlerFunc{half(hang)}, resumed, 2},
		"server errors":     {[]http.HandlerFunc{status(503), status(429), status(500)}, "", 4},
		"broken while down": {[]http.HandlerFunc{half(breakOff), status(502)}, resumed, 3},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMirror(t, tc.first...)
			got, err := m.get(t)
			if err != nil || !bytes.Equal(got, binary) {
				t.Fatalf("%d bytes, %v", len(got), err)
			}
			if len(m.ranges) != tc.tries || m.ranges[tc.tries-1] != tc.last {
				t.Fatalf("ranges %q", m.ranges)
			}
		})
	}
}

func TestDownloadFails(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(binary) }))
	defer plain.Close()
	length := func(n string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Content-Length", n) }
	}
	for name, tc := range map[string]struct {
		first []http.HandlerFunc
		want  string
		tries int
	}{
		"redirect to HTTP":   {again(redirect(plain.URL)), "a redirect to " + plain.URL + " is not HTTPS", 1},
		"redirect loop":      {again(redirect(kubeletPath)), "more than 5 redirects", 6},
		"404":                {again(status(404)), "HTTP 404 Not Found", 1},
		"503":                {again(status(503)), "HTTP 503 Service Unavailable", fetchTries},
		"too large":          {again(length("99999999999")), "over the limit", 1},
		"empty":              {again(length("0")), "no length", 1},
		"no length":          {again(func(w http.ResponseWriter, _ *http.Request) { w.(http.Flusher).Flush() }), "no length", 1},
		"not resumed":        {[]http.HandlerFunc{half(breakOff), half(breakOff)}, "did not resume", 2},
		"changed":            {[]http.HandlerFunc{half(breakOff), changed}, "the file changed", 2},
		"broken for good":    {append([]http.HandlerFunc{half(breakOff)}, again(status(503))...), "HTTP 503", fetchTries},
		"never a first byte": {again(func(_ http.ResponseWriter, r *http.Request) { breakOff(r) }), "EOF", fetchTries},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMirror(t, tc.first...)
			_, err := m.get(t)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), m.URL+kubeletPath+": ") {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if m.requests() != tc.tries {
				t.Fatalf("%d requests, want %d", m.requests(), tc.tries)
			}
		})
	}
}

func changed(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("ETag", `"2"`)
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", len(binary)/2, len(binary)-1, len(binary)))
	w.WriteHeader(http.StatusPartialContent)
}

func TestErrorAfterARedirectNamesTheHostOnly(t *testing.T) {
	addr := tunneltest.FreeAddr(t)
	_, err := newMirror(t, again(redirect("https://"+addr+"/file?signature=secret"))...).get(t)
	if err == nil || !strings.Contains(err.Error(), ": "+addr+": dial") || strings.Contains(err.Error(), "secret") {
		t.Fatal(err)
	}
}

func TestUntrustedServer(t *testing.T) {
	m := newMirror(t)
	r := m.releases(t, nil)
	r.HTTP.Transport.(*http.Transport).TLSClientConfig = nil
	r.Backoff.Min, r.Backoff.Max = time.Hour, time.Hour // a retry would show
	if _, err := read(t.Context(), r); err == nil || !strings.Contains(err.Error(), "failed to verify certificate") {
		t.Fatal(err)
	}
}

func TestErrorsReadTheSameEachTime(t *testing.T) {
	d := &download{url: &url.URL{Host: "github.com"}}
	reset := errors.New("connection reset by peer")
	addr := &net.TCPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 50001}
	for want, err := range map[string]error{
		"assets: read: connection reset by peer":                                                 &net.OpError{Op: "read", Net: "tcp", Source: addr, Addr: addr, Err: reset},
		"assets: dial tcp 10.0.0.1:50001: connection reset by peer":                              &net.OpError{Op: "dial", Net: "tcp", Addr: addr, Err: reset},
		"assets: lookup assets: timeout":                                                         &net.DNSError{Name: "assets", Server: "10.0.0.1:53", Err: "read udp 10.0.0.1:50001: i/o timeout", IsTimeout: true},
		"assets: lookup assets: no such host":                                                    &net.DNSError{Name: "assets", Server: "10.0.0.1:53", Err: "no such host", IsNotFound: true},
		"assets: lookup assets: the name server failed":                                          &net.DNSError{Name: "assets", Server: "10.0.0.1:53", Err: "read udp 10.0.0.1:50001: connection refused"},
		"assets: the certificate has expired or is not yet valid, or this node's clock is wrong": x509.CertificateInvalidError{Reason: x509.Expired, Detail: "current time 2027"},
	} {
		if got := d.from("assets", err).Error(); got != want {
			t.Errorf("got  %q\nwant %q", got, want)
		}
	}
}

func TestFetchTimeout(t *testing.T) {
	m := newMirror(t, half(hang))
	h := newHost(t, &newTarget, configMap("10.0.0.10", "maxPods: 50\n"),
		artifacts(map[string]string{newTarget.Build: binarySum + "  kubelet-v1.34.2-linux-arm64\n"}))
	r := m.releases(t, h.c)
	r.Stall = time.Hour
	h.fetcher = r
	a := h.agent()
	a.FetchTimeout = 200 * time.Millisecond
	if err := a.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonFetchFailed, "bytes: not downloaded within 200ms")
	if !strings.Contains(h.config, "maxPods: 50") {
		t.Fatalf("kubelet config not applied: %q", h.config)
	}
}

func TestDownloadEndsWithItsContext(t *testing.T) {
	m := newMirror(t, half(hang))
	r := m.releases(t, nil)
	r.Stall = time.Hour
	ctx, cancel := context.WithCancelCause(t.Context())
	body, err := r.Fetch(ctx, kubeletArt)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if _, err := io.ReadFull(body, make([]byte, len(binary)/2)); err != nil {
		t.Fatal(err)
	}
	cancel(errors.New("time is up"))
	want := fmt.Sprintf("%s%s: %d of %d bytes: time is up", m.URL, kubeletPath, len(binary)/2, len(binary))
	if _, err := body.Read(make([]byte, 1)); err == nil || err.Error() != want {
		t.Fatalf("%v, want %s", err, want)
	}
}

func TestRetryAfter(t *testing.T) {
	for s, want := range map[string]time.Duration{"": 0, "x": 0, "-1": 0, "7": 7 * time.Second, "86400": time.Minute} {
		if got := retryAfter(http.Header{"Retry-After": {s}}); got != want {
			t.Errorf("%q: %s, want %s", s, got, want)
		}
	}
	d := &download{backoff: tunnel.Backoff{Min: 2 * time.Second, Max: 2 * time.Second}}
	for asked, want := range map[time.Duration]time.Duration{0: time.Second, 10 * time.Second: 10 * time.Second} {
		if got := d.pause(permanent{statusError{"429", asked}}); got < want || got > 2*want {
			t.Errorf("asked for %s: %s", asked, got)
		}
	}
}

const proxyURLEnv = "TEST_RELEASES_URL"

// TestProxyChild is the process that TestProxy starts: the proxy's settings are read once.
func TestProxyChild(t *testing.T) {
	if os.Getenv(proxyURLEnv) == "" {
		t.Skip("run by TestProxy")
	}
	u, err := url.Parse(os.Getenv(proxyURLEnv))
	if err != nil {
		t.Fatal(err)
	}
	r := NewReleases(nil, u)
	r.Arch = "arm64"
	r.HTTP.Transport.(*http.Transport).TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	if got, err := read(t.Context(), r); err != nil || !bytes.Equal(got, binary) {
		t.Fatalf("%d bytes, %v", len(got), err)
	}
}

func TestProxy(t *testing.T) {
	m := newMirror(t)
	var mu sync.Mutex
	var asked []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.Method+" "+r.Host)
		mu.Unlock()
		up, err := net.Dial("tcp", m.Listener.Addr().String())
		if err != nil {
			t.Error(err)
			return
		}
		defer up.Close()
		w.WriteHeader(http.StatusOK)
		down, sent, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer down.Close()
		go func() { _, _ = io.Copy(up, sent) }() // the client may have begun already
		_, _ = io.Copy(down, up)
	}))
	defer proxy.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestProxyChild$", "-test.v")
	cmd.Env = append(os.Environ(), "HTTPS_PROXY="+proxy.URL, "NO_PROXY=", "GORACE=atexit_sleep_ms=0", proxyURLEnv+"=https://releases.invalid")
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS: TestProxyChild") {
		t.Fatalf("%v\n%s", err, out)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 1 || asked[0] != "CONNECT releases.invalid:443" {
		t.Fatalf("the proxy was asked for %q", asked)
	}
}

func TestDigest(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	name := "kubelet-v1.34.2-linux-arm64"
	r := &Releases{Arch: "arm64", Client: fake.NewClientBuilder().WithObjects(artifacts(map[string]string{
		"2026.12":   a + "  " + name + "\n" + b + "  kubelet-v1.34.2-linux-amd64\n",
		"2027.01":   b + "  " + name,
		"empty":     "",
		"twice":     a + "  " + name + "\n" + b + "  " + name + "\n",
		"short":     a[1:] + "  " + name + "\n",
		"upper":     strings.ToUpper(a) + "  " + name + "\n",
		"path":      a + "  bin/" + name + "\n",
		"blank":     a + "  " + name + "\n\n",
		"elsewhere": a + "  " + name + "\nnot a sum\n",
	})).Build()}
	for build, want := range map[string]string{"2026.12": a, "2027.01": b} { // two builds side by side
		if got, err := r.Digest(t.Context(), build, kubeletArt); err != nil || got != want {
			t.Errorf("%s: %s, %v", build, got, err)
		}
	}
	for build, want := range map[string]string{
		"2025.01": `has no build "2025.01"`, "empty": "no sum for " + name, "twice": "is there twice",
		"short": "line 1 is not", "upper": "line 1 is not", "path": "line 1 is not", "blank": "line 2 is not", "elsewhere": "line 2 is not",
	} {
		if got, err := r.Digest(t.Context(), build, kubeletArt); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %q, %v; want %q", build, got, err, want)
		}
	}
	r.Client = fake.NewClientBuilder().Build()
	if _, err := r.Digest(t.Context(), "2026.12", kubeletArt); err == nil || !strings.Contains(err.Error(), ArtifactsName) {
		t.Errorf("no ConfigMap: %v", err)
	}
}

func TestParseReleasesURL(t *testing.T) {
	for _, s := range []string{"http://mirror", "https://", "mirror", "https://u:p@mirror", "https://mirror?x=1", "https://mirror#x", ":"} {
		if u, err := ParseReleasesURL(s); err == nil {
			t.Errorf("%s accepted: %v", s, u)
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestSource: containerd and runc come from their own projects, unless there is a mirror.
func TestSource(t *testing.T) {
	const mirror = "https://mirror.example/x"
	arts := []Artifact{{KubeAPI, "0.9.0"}, {Kubelet, "v1.34.2"}, {Containerd, "2.3.8"}, {Runc, "1.5.3"}}
	defaults := []string{
		ReleasesURL + "/v0.9.0/2k8s-kube-api-0.9.0-linux-arm64",
		ReleasesURL + "/kubelet-v1.34.2/kubelet-v1.34.2-linux-arm64",
		"https://github.com/containerd/containerd/releases/download/v2.3.8/containerd-2.3.8-linux-arm64.tar.gz",
		"https://github.com/opencontainers/runc/releases/download/v1.5.3/runc.arm64",
	}
	for base, want := range map[string][]string{ReleasesURL: defaults, ReleasesURL + "/": defaults, mirror: {
		mirror + "/v0.9.0/2k8s-kube-api-0.9.0-linux-arm64",
		mirror + "/kubelet-v1.34.2/kubelet-v1.34.2-linux-arm64",
		mirror + "/containerd-2.3.8/containerd-2.3.8-linux-arm64.tar.gz",
		mirror + "/runc-1.5.3/runc-1.5.3-linux-arm64",
	}} {
		u, err := ParseReleasesURL(base)
		if err != nil {
			t.Fatal(err)
		}
		r := NewReleases(nil, u)
		r.Arch = "arm64"
		got := ""
		r.HTTP.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			got = req.URL.String()
			return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Request: req}, nil
		})
		for i, a := range arts {
			if _, err := r.Fetch(t.Context(), a); err == nil || got != want[i] {
				t.Errorf("%s: %s, want %s", base, got, want[i])
			}
		}
	}
}

// TestInstallFromReleases runs the agent with Releases as its Fetcher.
func TestInstallFromReleases(t *testing.T) {
	const kubeAPIPath = "/v0.9.0/2k8s-kube-api-0.9.0-linux-arm64"
	kubeAPI := []byte("2k8s-kube-api 0.9.0")
	sums := binarySum + "  kubelet-v1.34.2-linux-arm64\n" + sum(kubeAPI) + "  2k8s-kube-api-0.9.0-linux-arm64\n"
	for name, tc := range map[string]struct {
		setup    func(h *host, m *mirror)
		sums     string
		versions edgev1.Versions
		reason   string
		msg      string
		requests int
	}{
		"good":      {nil, sums, newVersions, edgev1.ReasonCurrent, "", 2},
		"wrong sum": {func(_ *host, m *mirror) { m.files[kubeAPIPath] = []byte("2k8s-kube-api 6.6.6") }, sums, oldVersions, edgev1.ReasonDigestMismatch, "2k8s-kube-api 0.9.0: sha256 is", 2},
		"truncated at the source": {func(_ *host, m *mirror) { m.files[kubeletPath] = binary[:100] }, sums, oldVersions,
			edgev1.ReasonDigestMismatch, "kubelet v1.34.2: sha256 is", 1},
		"bad binary":           {func(h *host, _ *mirror) { h.bad[newVersions.Kubelet] = true }, sums, oldVersions, edgev1.ReasonRolledBack, "kubelet v1.34.2: ", 2},
		"404":                  {func(_ *host, m *mirror) { delete(m.files, kubeAPIPath) }, sums, oldVersions, edgev1.ReasonFetchFailed, kubeAPIPath + ": HTTP 404", 2},
		"no sum":               {nil, "", oldVersions, edgev1.ReasonFetchFailed, "no sum for kubelet-v1.34.2-linux-arm64", 0},
		"on the disk":          {func(h *host, _ *mirror) { h.put(kubeletArt, binary) }, sums, newVersions, edgev1.ReasonCurrent, "", 1},
		"on the disk, and bad": {func(h *host, _ *mirror) { h.put(kubeletArt, binary[1:]) }, sums, newVersions, edgev1.ReasonCurrent, "", 2},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMirror(t)
			m.files[kubeAPIPath] = kubeAPI
			h := newHost(t, &newTarget, artifacts(map[string]string{"2026.12": "", newTarget.Build: tc.sums}))
			h.fetcher = m.releases(t, h.c)
			if tc.setup != nil {
				tc.setup(h, m)
			}
			h.pass()
			st := corev1.ConditionFalse
			if tc.reason == edgev1.ReasonCurrent {
				st = corev1.ConditionTrue
			}
			h.want(tc.versions, st, tc.reason, tc.msg)
			if m.requests() != tc.requests {
				t.Errorf("%d downloads, want %d", m.requests(), tc.requests)
			}
			if left := tempFiles(filepath.Join(h.dir, "bin")); len(left) > 0 {
				t.Errorf("left %q", left)
			}
			if gaveUp := tc.reason == edgev1.ReasonDigestMismatch || tc.reason == edgev1.ReasonRolledBack; gaveUp != (h.failedTarget() == nodes.Encode(newTarget)) {
				t.Errorf("failed target %q", h.failedTarget())
			}
		})
	}
}
