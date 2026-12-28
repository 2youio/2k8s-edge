// Package cache is the caching proxy of 2k8s-kube-api: get, list and watch
// answered from a per-identity bbolt store kept current by one upstream watch
// per identity and selection; everything else is passed through.
package cache

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/2youio/2k8s-edge/internal/kubeapi/offlinewrites"
)

const userAgent = "2k8s-kube-api"

// Config configures a Cache.
type Config struct {
	// Server is the apiserver's base URL.
	Server *url.URL
	// Transport carries bearer-token clients' requests, their token as sent.
	// Upgrades need it to be an *http.Transport, or to speak HTTP/1.1.
	Transport http.RoundTripper
	// KubeletTransport presents the kubelet's current client certificate (see
	// the function of that name); nil when kubelet clients are not served.
	KubeletTransport http.RoundTripper
	// KubeletName returns the kubelet certificate's subject: a verified local
	// client certificate with this common name is the kubelet. See CommonName.
	KubeletName func() (string, error)
	// OfflineWrites are writes answered with the apiserver out of reach: of annotations of this node and its pods as done, though
	// nobody gets them, and of LocalWrites, which are delivered later.
	OfflineWrites offlinewrites.Preset
	// Store is the disk cache.
	Store *Store
	// LocalWritesFile is where the objects of OfflineWrites.LocalWrites are kept; empty for not at all.
	LocalWritesFile string

	// Offline, if set, reports the tunnel down without trying it.
	Offline func() bool
	// NonResource, if set, answers paths that name no resource (discovery,
	// /version, OpenAPI); nil passes them through.
	NonResource func(http.ResponseWriter, *http.Request, Caller)
	// View, if set, is how clients see objects at first; SetView changes it.
	View View

	// History is how many events per selection local watches can resume from.
	History int
	// WatcherBuffer is how many events a local watcher may lag before it is dropped.
	WatcherBuffer int
	// Linger keeps an upstream watch this long after its last local watcher left.
	Linger time.Duration
	// MinBackoff and MaxBackoff bound the upstream watch's retry delay.
	MinBackoff, MaxBackoff time.Duration
	// UpstreamTimeout is how long a cacheable request waits for the apiserver's
	// answer to begin or go on before the cache answers as offline.
	UpstreamTimeout time.Duration
	// WatchTimeout is the least time an upstream watch runs before it is renewed.
	WatchTimeout time.Duration
	// Retention is how long a get, list or watch nobody repeats stays stored, not counting the
	// time offline.
	Retention time.Duration
	// KeyRefresh is how often the keys of ServiceAccount tokens are read again.
	KeyRefresh time.Duration
	// RetryAfter is the Retry-After of 503 answers.
	RetryAfter time.Duration
	// DeliverEvery is how often local writes are looked at that wait for their delivery.
	DeliverEvery time.Duration
	Logf         func(format string, args ...any)
	Now          func() time.Time
}

// Cache is an http.Handler serving the local Kubernetes API.
type Cache struct {
	cfg   Config
	proxy *httputil.ReverseProxy
	// upgrade is Config.Transport for requests to switch protocols.
	upgrade http.RoundTripper

	ctx  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup

	// slowUntil is until when (Unix ns) reads are answered as offline without
	// trying, after one timed out. Upstream watches still try.
	slowUntil atomic.Int64

	keys keyring

	mu    sync.Mutex
	creds map[Identity][]*client // accepted or vouched, last used first
	sels  map[selKey]*selection
	// viewed changes under mu.
	viewed atomic.Pointer[viewed]

	reports reports
	local   *localWrites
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
	cfg.WatchTimeout = cmp.Or(cfg.WatchTimeout, 5*time.Minute)
	cfg.Retention = cmp.Or(cfg.Retention, 30*24*time.Hour)
	cfg.KeyRefresh = max(cmp.Or(cfg.KeyRefresh, time.Hour), keyRetryMin)
	cfg.RetryAfter = cmp.Or(cfg.RetryAfter, 5*time.Second)
	cfg.DeliverEvery = cmp.Or(cfg.DeliverEvery, time.Second)
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	c := &Cache{
		cfg:   cfg,
		creds: map[Identity][]*client{}, sels: map[selKey]*selection{},
	}
	if err := c.loadKeys(); err != nil {
		return nil, err
	}
	c.ctx, c.stop = context.WithCancel(context.Background())
	pods, err := records[types.UID, podReport](cfg.Store, bucketReports)
	if err != nil {
		return nil, err
	}
	c.reports = reports{pods: pods, changed: make(chan struct{}, 1)}
	c.viewed.Store(newViewed(cfg.View, c.shownReports()))
	c.proxy, c.upgrade = c.newProxy(), http1Only(cfg.Transport)
	if c.local, err = c.openLocalWrites(); err != nil {
		return nil, fmt.Errorf("the writes kept offline: %w", err)
	}
	if err := cfg.Store.keepOnline(); err != nil {
		return nil, errors.Join(err, c.local.close())
	}
	if c.local != nil {
		c.wg.Go(func() { c.local.run(c.ctx) })
	}
	c.wg.Go(func() {
		select {
		case <-c.ctx.Done():
		case <-time.After(time.Minute): // by then offline tells the truth
			wait.UntilWithContext(c.ctx, c.prune, pruneEvery)
		}
	})
	if cfg.KubeletTransport != nil {
		c.wg.Go(func() { c.keepKeys(c.ctx) })
		c.wg.Go(func() { wait.UntilWithContext(c.ctx, c.dropGoneTokens, time.Minute) })
		c.wg.Go(func() { c.keepReports(c.ctx) })
	}
	return c, nil
}

// prune drops expired tokens and what nobody asked for within Retention. Offline it drops
// nothing: it could not be fetched again, and this clock may be wrong.
func (c *Cache) prune(ctx context.Context) {
	if c.offline() {
		return
	}
	now := c.now()
	err := c.local.seenOnline(now)
	if err == nil { // else the next start would take it that another version ran in between
		err = c.cfg.Store.SeenOnline(now)
	}
	if err != nil {
		c.cfg.Logf("cache: recording the time online: %v", err)
	}
	gone, err := c.cfg.Store.pruneTokens(now)
	if err != nil {
		c.cfg.Logf("cache: pruning tokens: %v", err)
	}
	c.pruneCredentials(now, gone)
	tokens, err := records[string, issuedToken](c.cfg.Store, bucketIssued)
	maps.DeleteFunc(tokens, func(_ string, t issuedToken) bool { return now.Before(t.Expiry) })
	if err = errors.Join(err, dropRecords(c.cfg.Store, bucketIssued, maps.Keys(tokens))); err != nil {
		c.cfg.Logf("cache: pruning issued tokens: %v", err)
	}
	cutoff := c.usedNow().Add(-c.cfg.Retention)
	unused, err := c.cfg.Store.unused(cutoff)
	for _, u := range unused {
		if !c.renewed(ctx, u) {
			err = errors.Join(err, c.dropUnused(u, cutoff))
		}
	}
	c.forgetIdle()
	if err != nil {
		c.cfg.Logf("cache: pruning: %v", err)
	}
}

// dropUnused drops u unless it was used since cutoff.
func (c *Cache) dropUnused(u storedSelection, cutoff time.Time) error {
	if u.sel.Get {
		_, err := c.cfg.Store.dropUnused(string(u.id), u.sel.key(), cutoff)
		return err
	}
	s, err := c.selection(u.id, u.sel)
	if err != nil {
		return err
	}
	return s.dropUnused(cutoff)
}

// http1Only is rt without HTTP/2, which cannot switch protocols, as exec over
// SPDY does.
func http1Only(rt http.RoundTripper) http.RoundTripper {
	t, ok := rt.(*http.Transport)
	if !ok {
		return rt
	}
	t = t.Clone()
	t.Protocols = new(http.Protocols)
	t.Protocols.SetHTTP1(true)
	if t.TLSClientConfig != nil {
		t.TLSClientConfig.NextProtos = nil // Clone leaves h2 in it
	}
	return t
}

// EndWatches ends every watch, local and upstream, and any new one: they would hold up a
// server that is to stop. Reads go on until Close.
func (c *Cache) EndWatches() { c.stop() }

// Close stops every upstream watch and waits for them.
func (c *Cache) Close() {
	c.stop()
	c.wg.Wait()
	if err := c.local.close(); err != nil {
		c.cfg.Logf("cache: closing the writes kept offline: %v", err)
	}
}

func (c *Cache) now() time.Time { return c.cfg.Now() }

// usedNow is the time that Retention counts from.
func (c *Cache) usedNow() time.Time { return c.cfg.Store.Online(c.now()) }

func (c *Cache) offline() bool { return c.cfg.Offline != nil && c.cfg.Offline() }

func (c *Cache) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cl, err := c.authenticate(r)
	if err != nil {
		writeStatus(w, r, err)
		return
	}
	_, _, isResource := splitPath(r.URL.Path)
	if _, _, ok := c.filters(cl, r); ok {
		if r, err = withoutTables(r); err != nil {
			writeStatus(w, r, err)
			return
		}
	}
	tokenOf, isTokenRequest := tokenRequestPath(r)
	pod, isPodStatus := podStatusPath(r)
	req, ok := parseRequest(r, cl.id)
	lw, isLocalWrite := c.local.of(r, cl)
	switch {
	case impersonating(r.Header) || cl.expired(c.now()):
		// Expired by this clock: the apiserver's decides, if it can be reached.
		c.passthrough(w, r, cl)
	case !isResource && c.cfg.NonResource != nil:
		c.cfg.NonResource(w, r, caller{c, cl})
	case isTokenRequest && cl.kubelet():
		c.serveTokenRequest(w, r, cl, tokenOf)
	case isPodStatus && cl.kubelet():
		c.servePodStatus(w, r, cl, pod)
	case isLocalWrite:
		c.serveLocalWrite(w, cl, lw)
	case !ok && isResource && c.offline():
		c.serveWriteOffline(w, r, cl)
	case !ok:
		c.passthrough(w, r, cl)
	case req.verb == verbWatch:
		c.serveWatch(w, r, cl, req)
	default:
		c.serveRead(w, r, cl, req)
	}
}

const impersonatePrefix = "Impersonate-"

func impersonating(h http.Header) bool {
	for k := range h {
		if strings.HasPrefix(k, impersonatePrefix) {
			return true
		}
	}
	return false
}

type clientKey struct{}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// send sends r upstream with cl's own credentials, and records that the
// apiserver accepts them. A 401 may be of a server it proxies to.
func (c *Cache) send(cl *client, r *http.Request) (*http.Response, error) {
	rt := c.cfg.Transport
	if cl.kubelet() {
		rt = c.cfg.KubeletTransport
		r.Header.Del("Authorization")
	} else {
		r.Header.Set("Authorization", "Bearer "+cl.token)
		if httpstream.IsUpgradeRequest(r) {
			rt = c.upgrade
		}
	}
	resp, err := rt.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	c.slowUntil.Store(0)
	// The apiserver authenticates before it authorizes or looks anything up.
	switch code := resp.StatusCode; {
	case code/100 == 2, code == http.StatusNotModified, code == http.StatusForbidden, code == http.StatusNotFound:
		c.accepted(cl)
	}
	return resp, nil
}

// newProxy passes requests through as sent, with the client's own credentials.
func (c *Cache) newProxy() *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(c.cfg.Server)
			if pr.In.Method != http.MethodGet { // noteWritten reads the answer
				pr.Out.Header.Del("Accept-Encoding")
			}
		},
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			return c.send(r.Context().Value(clientKey{}).(*client), r)
		}),
		ModifyResponse: c.noteWritten,
		FlushInterval:  -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			c.passthroughFailed(w, r, r.Context().Value(clientKey{}).(*client), err)
		},
	}
}

func (c *Cache) passthroughFailed(w http.ResponseWriter, r *http.Request, cl *client, err error) {
	if r.Context().Err() == nil {
		c.cfg.Logf("cache: pass-through %s %s: %v", r.Method, r.URL.Path, err)
		if !isStatus(err) {
			err = c.refusal(cl)
		}
		writeStatus(w, r, err)
	}
}

// passthrough sends r upstream unchanged; offline it gets 503, or 401 if its token has expired.
func (c *Cache) passthrough(w http.ResponseWriter, r *http.Request, cl *client) {
	if c.offline() {
		writeStatus(w, r, c.refusal(cl))
		return
	}
	if gvr, v, ok := c.filters(cl, r); ok {
		c.serveFiltered(w, r, cl, gvr, v)
		return
	}
	var f *flight
	if c.local != nil && writeVerbs[r.Method] != "" { // one that is not kept offline, as with impersonation
		sel, _, _ := objectPath(r.URL.Path)
		f = c.local.begin(sel)
		defer c.local.end(f)
		if f != nil && r.Method == http.MethodPost && sel.Name == "" {
			var err error
			if _, sel.Name, err = peekName(w, r); err != nil {
				writeStatus(w, r, err)
				return
			}
		}
		if f != nil && c.local.waits(sel) {
			writeStatus(w, r, c.unavailableAs("the apiserver has yet to get the node's version of the object"))
			return
		}
	}
	c.forward(w, r, cl, f)
}

// forward sends r upstream; f is nil if it is no write of what localWrites keep.
func (c *Cache) forward(w http.ResponseWriter, r *http.Request, cl *client, f *flight) {
	ctx := context.WithValue(r.Context(), clientKey{}, cl)
	if f != nil {
		ctx = context.WithValue(ctx, flightKey{}, f)
	}
	c.proxy.ServeHTTP(w, r.WithContext(ctx))
}
