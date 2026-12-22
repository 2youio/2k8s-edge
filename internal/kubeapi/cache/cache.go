// Package cache is the caching proxy of 2k8s-kube-api: get, list and watch
// answered from a per-identity bbolt store kept current by one upstream watch
// per identity and selection; everything else is passed through.
package cache

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const userAgent = "2k8s-kube-api"

// Config configures a Cache.
type Config struct {
	// Server is the apiserver's base URL.
	Server *url.URL
	// Transport carries bearer-token clients' requests, their token as sent.
	Transport http.RoundTripper
	// KubeletTransport presents the kubelet's current client certificate
	// (see CertFile); nil when kubelet clients are not served.
	KubeletTransport http.RoundTripper
	// KubeletName returns the kubelet certificate's subject: a verified local
	// client certificate with this common name is the kubelet.
	KubeletName func() (string, error)
	// Store is the disk cache.
	Store *Store

	// Offline, if set, reports the tunnel down without trying it.
	Offline func() bool
	// NonResource, if set, answers paths that name no resource (discovery,
	// /version, OpenAPI); nil passes them through.
	NonResource http.Handler
	// Filter, if set, rewrites or drops (false) each object on its way to a
	// client (S6). Objects are shared: it must return a copy to change one.
	Filter func(Identity, schema.GroupVersionResource, runtime.Object) (runtime.Object, bool)

	// History is how many events per selection local watches can resume from.
	History int
	// WatcherBuffer is how many events a local watcher may lag before it is dropped.
	WatcherBuffer int
	// Linger keeps an upstream watch this long after its last local watcher left.
	Linger time.Duration
	// MinBackoff and MaxBackoff bound the upstream watch's retry delay.
	MinBackoff, MaxBackoff time.Duration
	// RetryAfter is the Retry-After of 503 answers.
	RetryAfter time.Duration
	Logf       func(format string, args ...any)
	Now        func() time.Time
}

// Cache is an http.Handler serving the local Kubernetes API.
type Cache struct {
	cfg   Config
	store *Store
	proxy *httputil.ReverseProxy

	ctx  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup

	mu     sync.Mutex
	tokens map[string]struct{} // hashes of accepted tokens
	creds  map[Identity]*client
	sels   map[string]*selection
}

// New returns a Cache; Close stops its upstream watches.
func New(cfg Config) (*Cache, error) {
	if cfg.Server == nil || cfg.Transport == nil || cfg.Store == nil {
		return nil, errors.New("cache: Server, Transport and Store are required")
	}
	if (cfg.KubeletTransport == nil) != (cfg.KubeletName == nil) {
		return nil, errors.New("cache: KubeletTransport and KubeletName go together")
	}
	setDefault(&cfg.History, 1000)
	setDefault(&cfg.WatcherBuffer, 1000)
	setDefault(&cfg.Linger, time.Minute)
	setDefault(&cfg.MinBackoff, 500*time.Millisecond)
	setDefault(&cfg.MaxBackoff, 30*time.Second)
	setDefault(&cfg.RetryAfter, 5*time.Second)
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	c := &Cache{
		cfg: cfg, store: cfg.Store,
		tokens: map[string]struct{}{}, creds: map[Identity]*client{}, sels: map[string]*selection{},
	}
	c.ctx, c.stop = context.WithCancel(context.Background())
	c.proxy = c.newProxy()
	return c, nil
}

func setDefault[T comparable](v *T, def T) {
	var zero T
	if *v == zero {
		*v = def
	}
}

// Close stops every upstream watch and waits for them.
func (c *Cache) Close() {
	c.stop()
	c.wg.Wait()
}

func (c *Cache) now() time.Time { return c.cfg.Now() }

func (c *Cache) offline() bool { return c.cfg.Offline != nil && c.cfg.Offline() }

func (c *Cache) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cl, err := c.authenticate(r)
	if err != nil {
		if errors.Is(err, errUnauthenticated) {
			writeStatus(w, r, unauthorized())
		} else {
			writeStatus(w, r, err)
		}
		return
	}
	if !resourcePath(r.URL.Path) && c.cfg.NonResource != nil {
		c.cfg.NonResource.ServeHTTP(w, r)
		return
	}
	req, ok := parseRequest(r)
	if ok && !impersonating(r.Header) {
		_, ok = negotiate(r.Header.Get("Accept"), req.verb, true)
	} else {
		ok = false
	}
	switch {
	case !ok:
		c.passthrough(w, r, cl)
	case req.verb == verbWatch:
		c.serveWatch(w, r, cl, req)
	default:
		c.serveRead(w, r, cl, req)
	}
}

// resourcePath reports whether p names a resource, not discovery or /version.
func resourcePath(p string) bool {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	return (parts[0] == "api" && len(parts) >= 3) || (parts[0] == "apis" && len(parts) >= 4)
}

func impersonating(h http.Header) bool {
	for k := range h {
		if strings.HasPrefix(k, "Impersonate-") {
			return true
		}
	}
	return false
}

type clientKey struct{}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// newProxy passes requests through as sent, with the client's own credentials.
func (c *Cache) newProxy() *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(c.cfg.Server)
			if pr.In.Context().Value(clientKey{}).(*client).kubelet() {
				pr.Out.Header.Del("Authorization")
			}
		},
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			return c.transport(r.Context().Value(clientKey{}).(*client)).RoundTrip(r)
		}),
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode/100 == 2 {
				c.accepted(resp.Request.Context().Value(clientKey{}).(*client))
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				c.cfg.Logf("cache: pass-through %s %s: %v", r.Method, r.URL.Path, err)
				c.unavailable(w, r)
			}
		},
	}
}

// passthrough sends r upstream unchanged; offline it gets 503.
func (c *Cache) passthrough(w http.ResponseWriter, r *http.Request, cl *client) {
	if c.offline() {
		c.unavailable(w, r)
		return
	}
	c.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientKey{}, cl)))
}
