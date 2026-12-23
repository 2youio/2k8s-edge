package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// ArtifactsName is the ConfigMap, in ConfigNamespace, with the SHA-256 sums of the builds'
// binaries. Each key is a build, each value its sums as sha256sum prints them.
const ArtifactsName = edgev1.ArtifactsName

// ReleasesURL is where GitHub serves the files of this repository's releases.
const ReleasesURL = "https://github.com/2youio/2k8s-edge/releases/download"

const (
	maxRedirects = 5
	// maxArtifactSize is several times the size of a kubelet.
	maxArtifactSize = 512 << 20
	// fetchTries is how often in a row a download may fail without any progress.
	fetchTries = 5
	// maxRetryAfter limits how long a server may ask to wait.
	maxRetryAfter = 60 // seconds
)

// Releases is the Fetcher of binaries in GitHub releases, or in a mirror of them. The sums come
// from the cluster: who can change a release cannot make a node run another binary.
type Releases struct {
	// Client reads the ConfigMap ArtifactsName.
	Client client.Reader
	// URL is where <tag>/<file> is found: ReleasesURL, or a mirror that has all.
	URL  *url.URL
	Arch string
	HTTP *http.Client
	// Stall is how long a download may go without a byte.
	Stall time.Duration
	// Backoff is between the tries of a download.
	Backoff tunnel.Backoff
}

// NewReleases returns a Releases for this machine's architecture.
func NewReleases(c client.Reader, base *url.URL) *Releases {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return &Releases{Client: c, URL: base, Arch: runtime.GOARCH, Stall: 30 * time.Second,
		Backoff: tunnel.Backoff{Min: 2 * time.Second, Max: 30 * time.Second},
		HTTP: &http.Client{CheckRedirect: checkRedirect, Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			DisableCompression:    true, // it would hide the length
			DisableKeepAlives:     true, // downloads are rare, and a retry needs a new connection
		}}}
}

// ParseReleasesURL checks the URL of a mirror.
func ParseReleasesURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("%s is not a plain https:// URL", u.Redacted())
	}
	return u, nil
}

func checkRedirect(r *http.Request, via []*http.Request) error {
	if r.URL.Scheme != "https" {
		return permanent{fmt.Errorf("a redirect to %s://%s is not HTTPS", r.URL.Scheme, r.URL.Host)}
	}
	if len(via) > maxRedirects {
		return permanent{fmt.Errorf("more than %d redirects", maxRedirects)}
	}
	return nil
}

// permanent is an error that a try right after would only repeat.
type permanent struct{ error }

func (e permanent) Unwrap() error { return e.error }

// source is where an artefact is downloaded from: <URL>/<tag>/<file>, but containerd and runc from the releases of
// their own projects if URL is the default.
func (r *Releases) source(a Artifact) *url.URL {
	if strings.TrimRight(r.URL.String(), "/") == ReleasesURL {
		switch a.Component {
		case Containerd:
			return r.URL.ResolveReference(&url.URL{Path: "/containerd/containerd/releases/download/v" + a.Version + "/" + r.file(a)})
		case Runc:
			return r.URL.ResolveReference(&url.URL{Path: "/opencontainers/runc/releases/download/v" + a.Version + "/runc." + r.Arch})
		}
	}
	return r.URL.JoinPath(tag(a), r.file(a))
}

// file is the name of an artefact in the sums, in this repository's releases and in a mirror.
func (r *Releases) file(a Artifact) string {
	name := fmt.Sprintf("%s-%s-linux-%s", a.Component, a.Version, r.Arch)
	if a.Component == Containerd {
		name += ".tar.gz"
	}
	return name
}

// tag is the release that holds an artefact, or its folder in a mirror: v0.9.0, kubelet-v1.34.2, or containerd-2.3.8.
func tag(a Artifact) string {
	if a.Component == KubeAPI {
		return "v" + a.Version
	}
	return string(a.Component) + "-" + a.Version
}

// Digest implements Fetcher.
func (r *Releases) Digest(ctx context.Context, build string, a Artifact) (string, error) {
	var cm corev1.ConfigMap
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: ConfigNamespace, Name: ArtifactsName}, &cm); err != nil {
		return "", err
	}
	where := fmt.Sprintf("ConfigMap %s/%s", ConfigNamespace, ArtifactsName)
	data, ok := cm.Data[build]
	if !ok {
		return "", fmt.Errorf("%s has no build %q", where, build)
	}
	sum, err := r.sumOf(data, a)
	if err != nil {
		return "", fmt.Errorf("%s, build %s: %w", where, build, err)
	}
	return sum, nil
}

// sumOf finds an artefact in the sums of a build.
func (r *Releases) sumOf(data string, a Artifact) (string, error) {
	sums, err := parseSums(data)
	if err != nil {
		return "", err
	}
	sum, ok := sums[r.file(a)]
	if !ok {
		return "", fmt.Errorf("no sum for %s", r.file(a))
	}
	return sum, nil
}

var sumRE = regexp.MustCompile(`^([0-9a-f]{64})  (` + versionPattern + `)$`)

// parseSums reads the output of sha256sum. One bad line spoils all: a sum is right or missing.
func parseSums(s string) (map[string]string, error) {
	sums := map[string]string{}
	n := 0
	for line := range strings.Lines(s) {
		n++
		m := sumRE.FindStringSubmatch(strings.TrimSuffix(line, "\n"))
		if m == nil {
			return nil, fmt.Errorf("line %d is not \"<sha256>  <file>\"", n)
		}
		if _, ok := sums[m[2]]; ok {
			return nil, fmt.Errorf("line %d: %s is there twice", n, m[2])
		}
		sums[m[2]] = m[1]
	}
	return sums, nil
}

// Fetch implements Fetcher. What it returns goes on after an interruption where it stopped.
func (r *Releases) Fetch(ctx context.Context, a Artifact) (io.ReadCloser, error) {
	d := &download{ctx: ctx, r: r, url: r.source(a), backoff: r.Backoff}
	if err := d.retry(d.open()); err != nil {
		return nil, err
	}
	return d, nil
}

// download reads a file, over as many connections as that takes.
type download struct {
	ctx     context.Context
	r       *Releases
	url     *url.URL
	backoff tunnel.Backoff
	fails   int // in a row

	resp   *http.Response // of the current connection; nil for none
	cancel context.CancelCauseFunc

	off, size int64
	etag      string
}

var errStalled = errors.New("the download stalled")

// open connects at the current offset.
func (d *download) open() error {
	ctx, cancel := context.WithCancelCause(d.ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.url.String(), nil)
	if err != nil {
		cancel(nil)
		return permanent{err}
	}
	if d.off > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", d.off))
	}
	resp, err := d.r.HTTP.Do(req)
	if err != nil {
		cancel(nil)
		// Not the URL: a redirect's holds a signature, new each time.
		if e, ok := errors.AsType[*url.Error](err); ok {
			err = e.Err
			if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
				err = permanent{err}
			}
			if u, uerr := url.Parse(e.URL); uerr == nil {
				err = d.from(u.Host, err)
			}
		}
		return err
	}
	if err := d.check(resp); err != nil {
		resp.Body.Close()
		cancel(nil)
		return d.from(resp.Request.URL.Host, err)
	}
	d.resp, d.cancel = resp, cancel
	return nil
}

// Steady drops from the error of a request what differs from one try to the next: ports, resolvers, the
// time. Else a condition would change each time.
func Steady(err error) error {
	if e, ok := errors.AsType[*net.DNSError](err); ok {
		cause := "the name server failed"
		if e.IsTimeout {
			cause = "timeout"
		} else if e.IsNotFound {
			cause = "no such host"
		}
		return fmt.Errorf("lookup %s: %s", e.Name, cause)
	} else if e, ok := errors.AsType[*net.OpError](err); ok && e.Source != nil {
		return fmt.Errorf("%s: %w", e.Op, e.Err)
	} else if e, ok := errors.AsType[x509.CertificateInvalidError](err); ok && e.Reason == x509.Expired {
		return permanent{errors.New("the certificate has expired or is not yet valid, or this node's clock is wrong")}
	}
	return err
}

// from names the host of an error when a redirect led there.
func (d *download) from(host string, err error) error {
	err = Steady(err)
	if host == d.url.Host {
		return err
	}
	return fmt.Errorf("%s: %w", host, err)
}

// check accepts the answer to the first request, or to one for the rest of the same file.
func (d *download) check(resp *http.Response) error {
	if d.off > 0 && resp.StatusCode == http.StatusPartialContent {
		want := fmt.Sprintf("bytes %d-%d/%d", d.off, d.size-1, d.size)
		if got := resp.Header.Get("Content-Range"); got != want || resp.Header.Get("ETag") != d.etag {
			return permanent{errors.New("the file changed during the download")}
		}
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		err := error(statusError{resp.Status, retryAfter(resp.Header)})
		switch c := resp.StatusCode; {
		case c >= 500, c == http.StatusTooManyRequests, c == http.StatusRequestTimeout:
			return err
		}
		return permanent{err}
	}
	if d.off > 0 {
		return permanent{errors.New("the download broke off, and the server did not resume it")}
	}
	switch n := resp.ContentLength; {
	case n <= 0:
		return permanent{errors.New("the server gives no length")}
	case n > maxArtifactSize:
		return permanent{fmt.Errorf("%d bytes are over the limit of %d", n, maxArtifactSize)}
	}
	d.size, d.etag = resp.ContentLength, resp.Header.Get("ETag")
	return nil
}

type statusError struct {
	status     string
	retryAfter time.Duration
}

func (e statusError) Error() string { return "HTTP " + e.status }

func retryAfter(h http.Header) time.Duration {
	s, err := strconv.Atoi(h.Get("Retry-After"))
	if err != nil || s < 0 {
		return 0
	}
	return time.Duration(min(s, maxRetryAfter)) * time.Second
}

// retry connects again after err until that works or trying is over.
func (d *download) retry(err error) error {
	for err != nil {
		_ = d.Close()
		d.fails++
		if _, ok := errors.AsType[permanent](err); ok || d.fails >= fetchTries {
			return d.failed(err)
		}
		select {
		case <-d.ctx.Done():
			cause := context.Cause(d.ctx)
			if !errors.Is(err, cause) {
				cause = fmt.Errorf("%w, last error: %w", cause, err)
			}
			return d.failed(fmt.Errorf("%d of %d bytes: %w", d.off, d.size, cause))
		case <-time.After(d.pause(err)):
		}
		err = d.open()
	}
	return nil
}

// pause is how long to wait after err.
func (d *download) pause(err error) time.Duration {
	next := d.backoff.Next()
	if e, ok := errors.AsType[statusError](err); ok && e.retryAfter > next {
		return wait.Jitter(e.retryAfter, 0.5) // other nodes were told the same
	}
	return next
}

// failed names the file in err.
func (d *download) failed(err error) error { return fmt.Errorf("%s: %w", d.url, err) }

// Read implements io.Reader.
func (d *download) Read(p []byte) (int, error) {
	for d.off < d.size {
		n, err := d.read(p[:min(int64(len(p)), d.size-d.off)])
		if n > 0 {
			d.off += int64(n)
			d.fails = 0
			d.backoff.Reset()
			return n, nil // the next read has the error again
		}
		if err := d.retry(err); err != nil {
			return 0, err
		}
	}
	return 0, io.EOF
}

// read reads from the current connection, and ends it when nothing comes.
func (d *download) read(p []byte) (int, error) {
	stall := time.AfterFunc(d.r.Stall, func() { d.cancel(errStalled) })
	defer stall.Stop()
	n, err := d.resp.Body.Read(p)
	switch {
	case err == nil:
	case context.Cause(d.resp.Request.Context()) == errStalled:
		err = errStalled
	case errors.Is(err, io.EOF): // before d.size
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		err = d.from(d.resp.Request.URL.Host, err)
	}
	return n, err
}

// Close implements io.Closer.
func (d *download) Close() error {
	if d.resp == nil {
		return nil
	}
	d.cancel(nil)
	err := d.resp.Body.Close()
	d.resp = nil
	return err
}
