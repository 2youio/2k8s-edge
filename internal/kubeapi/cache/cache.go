// Package cache is the caching proxy of 2k8s-kube-api: get, list and watch
// answered from a per-identity bbolt store kept current by one upstream watch
// per identity and selection; everything else is passed through.
package cache

import (
	"cmp"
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
	// (tunnel.KeyPairLoader); nil when kubelet clients are not served.
	KubeletTransport http.RoundTripper
	// KubeletName returns the kubelet certificate's subject: a verified local
	// client certificate with this common name is the kubelet. See CommonName.
	KubeletName func() (string, error)
	// Store is the disk cache.
	Store *Store

	// Offline, if set, reports the tunnel down without trying it.
	Offline func() bool
	// NonResource, if set, answers paths that name no resource (discovery,
	// /version, OpenAPI); nil passes them through.
	NonResource http.Handler
	// Filter, if set, rewrites each object on its way to a client (S6).
	// Objects are shared: it must return a copy to change one.
	Filter func(Identity, schema.GroupVersionResource, runtime.Object) runtime.Object

	// History is how many events per selection local watches can resume from.
	History int
	// WatcherBuffer is how many events a local watcher may lag before it is dropped.
	WatcherBuffer int
	// Linger keeps an upstream watch this long after its last local watcher left.
	Linger time.Duration
	// MinBackoff and MaxBackoff bound the upstream watch's retry delay.
	MinBackoff, MaxBackoff time.Duration
	// UpstreamTimeout is how long a cacheable request waits for the apiserver's
	// answer to begin before the cache answers as offline.
	UpstreamTimeout time.Duration
	// GetRetention is how long an object got by name stays stored unrefreshed.
	GetRetention time.Duration
	// RetryAfter is the Retry-After of 503 answers.
	RetryAfter time.Duration
	Logf       func(format string, args ...any)
	Now        func() time.Time
}

// Cache is an http.Handler serving the local Kubernetes API.
type Cache struct {
	cfg   Config
	proxy *httputil.ReverseProxy

	ctx  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup

	mu    sync.Mutex
	creds map[Identity]*client
	sels  map[selKey]*selection
}

// New returns a Cache; Close stops its upstream watches.
func New(cfg Config) (*Cache, error) {
	if cfg.Server == nil || cfg.Transport == nil || cfg.Store == nil {
		return nil, errors.New("cache: Server, Transport and Store are required")
	}
	if (cfg.KubeletTransport == nil) != (cfg.KubeletName == nil) {
		return nil, errors.New("cache: KubeletTransport and KubeletName go together")
	}
	cfg.History = cmp.Or(cfg.History, 1000)
	cfg.WatcherBuffer = cmp.Or(cfg.WatcherBuffer, 1000)
	cfg.Linger = cmp.Or(cfg.Linger, time.Minute)
	cfg.MinBackoff = cmp.Or(cfg.MinBackoff, 500*time.Millisecond)
	cfg.MaxBackoff = cmp.Or(cfg.MaxBackoff, 30*time.Second)
	cfg.UpstreamTimeout = cmp.Or(cfg.UpstreamTimeout, 10*time.Second)
	cfg.GetRetention = cmp.Or(cfg.GetRetention, 30*24*time.Hour)
	cfg.RetryAfter = cmp.Or(cfg.RetryAfter, 5*time.Second)
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	c := &Cache{
		cfg:   cfg,
		creds: map[Identity]*client{}, sels: map[selKey]*selection{},
	}
	c.ctx, c.stop = context.WithCancel(context.Background())
	c.proxy = c.newProxy()
	c.wg.Go(c.pruneLoop)
	return c, nil
}

// pruneLoop drops the gets nobody repeated within GetRetention.
func (c *Cache) pruneLoop() {
	for {
		if err := c.cfg.Store.pruneGets(c.now().Add(-c.cfg.GetRetention)); err != nil {
			c.cfg.Logf("cache: pruning gets: %v", err)
		}
		select {
		case <-c.ctx.Done():
			return
		case <-time.After(time.Hour):
		}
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
		writeStatus(w, r, err)
		return
	}
	if _, _, ok := splitPath(r.URL.Path); !ok && c.cfg.NonResource != nil {
		c.cfg.NonResource.ServeHTTP(w, r)
		return
	}
	req, ok := parseRequest(r)
	switch {
	case !ok || impersonating(r.Header):
		c.passthrough(w, r, cl)
	case req.verb == verbWatch:
		c.serveWatch(w, r, cl, req)
	default:
		c.serveRead(w, r, cl, req)
	}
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

// send sends r upstream with cl's own credentials, and records whether the
// apiserver accepts them.
func (c *Cache) send(cl *client, r *http.Request) (*http.Response, error) {
	rt := c.cfg.Transport
	if cl.kubelet() {
		rt = c.cfg.KubeletTransport
		r.Header.Del("Authorization")
	} else {
		r.Header.Set("Authorization", "Bearer "+cl.token)
	}
	resp, err := rt.RoundTrip(r)
	switch {
	case err != nil:
	case resp.StatusCode/100 == 2:
		c.accepted(cl)
	case resp.StatusCode == http.StatusUnauthorized:
		c.refused(cl)
	}
	return resp, err
}

// newProxy passes requests through as sent, with the client's own credentials.
func (c *Cache) newProxy() *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) { pr.SetURL(c.cfg.Server) },
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			return c.send(r.Context().Value(clientKey{}).(*client), r)
		}),
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				c.cfg.Logf("cache: pass-through %s %s: %v", r.Method, r.URL.Path, err)
				writeStatus(w, r, c.unavailable())
			}
		},
	}
}

// passthrough sends r upstream unchanged; offline it gets 503.
func (c *Cache) passthrough(w http.ResponseWriter, r *http.Request, cl *client) {
	if c.offline() {
		writeStatus(w, r, c.unavailable())
		return
	}
	c.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientKey{}, cl)))
}
