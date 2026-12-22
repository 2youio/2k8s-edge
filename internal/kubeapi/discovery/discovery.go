// Package discovery answers API discovery, /version and OpenAPI on the edge: the
// apiserver's own bytes and ETags, by identity and Accept, asked for again while
// online and from the disk cache while offline.
package discovery

import (
	"cmp"
	"compress/gzip"
	"context"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
)

const (
	versionPath = "/version"
	apiPath     = "/api"
	apisPath    = "/apis"
	openAPIV2   = "/openapi/v2"
	openAPIV3   = "/openapi/v3"
)

// Config configures a Handler.
type Config struct {
	// Store is the cache's; the documents have their own buckets in it.
	Store *cache.Store
	// Tunnel reports whether the tunnel is up; changed closes when that may be different.
	Tunnel func() (up bool, changed <-chan struct{})

	// Interval is the longest time between refreshes while the tunnel is up.
	Interval time.Duration
	// Spread is the time over which a reconnect's refresh is spread, as many edges
	// may reconnect at once.
	Spread time.Duration
	// Retry is how long after a failed refresh the next one comes at first; it doubles
	// up to Interval.
	Retry time.Duration
	// Retention is how long the documents of an identity that is gone stay stored, not counting
	// the time offline.
	Retention time.Duration
	Logf      func(format string, args ...any)
	Now       func() time.Time
}

// Handler answers requests as the cache's Config.NonResource.
type Handler struct {
	cfg   Config
	store store

	// Of Run alone: how many refreshes there were, what they found current, and the
	// ETags of aggregated /api and /apis.
	passes     int
	verified   map[docKey]verified
	aggregated [2]string
}

// New returns a Handler; Run keeps its documents current.
func New(cfg Config) *Handler {
	cfg.Interval = cmp.Or(cfg.Interval, 10*time.Minute)
	cfg.Spread = cmp.Or(cfg.Spread, 2*time.Minute)
	cfg.Retry = cmp.Or(cfg.Retry, time.Minute)
	cfg.Retention = cmp.Or(cfg.Retention, 30*24*time.Hour)
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Handler{cfg: cfg, store: store{cfg.Store}, verified: map[docKey]verified{}}
}

// cacheable returns the OpenAPI v3 hash a request asks for, and whether the
// request is one for a document the cache keeps.
func cacheable(r *http.Request) (hash string, ok bool) {
	// no-cache asks whether the apiserver itself answers.
	if r.Method != http.MethodGet || strings.Contains(r.Header.Get("Cache-Control"), "no-cache") ||
		len(accept(r)) > 1024 || !isDocument(r.URL.Path) {
		return "", false
	}
	for k, v := range r.URL.Query() {
		switch {
		case k == "timeout": // client-go's, of the request
		case k == "hash" && isGroupSpec(r.URL.Path):
			hash = v[0]
		default:
			return "", false
		}
	}
	return hash, true
}

func accept(r *http.Request) string { return strings.Join(r.Header.Values("Accept"), ",") }

// isGroupSpec reports whether path is an OpenAPI v3 document of a group version.
func isGroupSpec(path string) bool { return strings.HasPrefix(path, openAPIV3+"/") }

// isProxied reports whether another API server may be the one that answers path: its
// 401 or 429 says nothing about the client or the apiserver.
func isProxied(path string) bool {
	return strings.HasPrefix(path, apisPath+"/") || strings.HasPrefix(path, openAPIV3+apisPath+"/")
}

// isDocument is of paths that name no resource.
func isDocument(p string) bool {
	if path.Clean(p) != p {
		return false
	}
	switch p {
	case versionPath, apiPath, apisPath, openAPIV2, openAPIV3:
		return true
	}
	return isGroupSpec(p) || strings.HasPrefix(p, apiPath+"/") || strings.HasPrefix(p, apisPath+"/")
}

// Serve is a cache.Config.NonResource.
func (h *Handler) Serve(w http.ResponseWriter, r *http.Request, cl cache.Caller) {
	hash, ok := cacheable(r)
	if !ok {
		cl.Passthrough(w, r)
		return
	}
	have := record{Path: r.URL.Path, Accept: accept(r)}
	doc, other, err := h.fetch(r.Context(), cl, have, false)
	switch {
	case other != nil:
		defer other.Body.Close()
		if err := relay(w, other); err != nil {
			h.cfg.Logf("discovery: %s for %s: %v", have.Path, cl.Identity(), err)
			cl.Fail(w, r, err)
		}
		return
	case err != nil: // out of reach
		if err := cl.Vouch(); err != nil {
			cl.Fail(w, r, err)
			return
		}
		if doc.record, ok = h.offline(cl, have); !ok {
			cl.Fail(w, r, err)
			return
		}
	}
	if err := h.write(w, r, cl, doc, hash); err != nil && r.Context().Err() == nil {
		h.cfg.Logf("discovery: answering %s to %s: %v", doc.Path, cl.Identity(), err)
	}
}

// offline returns what cl, which is vouched for, was given for want, or else for its
// path under another Accept that suits the client's.
func (h *Handler) offline(cl cache.Caller, want record) (record, bool) {
	recs, err := h.store.records(cl.Identity(), want.Path)
	h.logStore(cl, want, err)
	for _, r := range recs {
		if r.Accept == want.Accept {
			return r, true
		}
	}
	return preferred(want.Accept, recs)
}

// fetch asks the apiserver for want's document as cl, and stores it if it is new to
// cl. An answer that is no document is returned as other, for the caller to close; an
// error means that the apiserver is out of reach.
func (h *Handler) fetch(ctx context.Context, cl cache.Caller, want record, background bool) (doc document, other *http.Response, err error) {
	// Another identity's ETag may be newer, and saves the body: a 304 is an answer to
	// cl, by its own rights, just as well.
	own, newest, err := h.store.get(cl.Identity(), want.Path, want.Accept)
	h.logStore(cl, want, err)
	hdr := http.Header{"Accept-Encoding": {"gzip"}}
	if want.Accept != "" {
		hdr.Set("Accept", want.Accept)
	}
	if newest.ETag != "" {
		hdr.Set("If-None-Match", newest.ETag)
	}
	// With nothing stored there is no better answer than a late one.
	resp, err := h.ask(ctx, cl, want.Path, hdr, background || !own.stored())
	if err != nil {
		return document{}, nil, err
	}
	switch resp.StatusCode {
	case http.StatusNotModified:
		resp.Body.Close()
		doc.record = newest
	case http.StatusOK:
		doc, err = readDocument(resp, record{Path: want.Path, Accept: want.Accept})
		resp.Body.Close()
		if err != nil {
			return document{}, nil, err
		}
		doc.Fetched = max(doc.Fetched, newest.Fetched+1) // also when the clock went back
	default:
		if code := resp.StatusCode; own.stored() && (code == http.StatusForbidden || code == http.StatusNotFound) {
			h.logStore(cl, want, h.store.drop(cl.Identity(), own))
		}
		return document{}, resp, nil
	}
	// Empty is how OpenAPI v3 fails. An older record of the same is stored again, to be the newest.
	if doc.Size > 0 && (!doc.same(own) || own.Fetched < newest.Fetched) {
		h.logStore(cl, want, h.store.put(cl.Identity(), doc, h.store.Online(h.cfg.Now())))
	}
	return doc, nil, nil
}

// ask gets path as cl.
func (h *Handler) ask(ctx context.Context, cl cache.Caller, path string, hdr http.Header, background bool) (*http.Response, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, (&url.URL{Path: path}).String(), nil)
	if err != nil {
		return nil, err
	}
	r.Header = hdr
	resp, err := cl.Send(r, background)
	if err == nil && resp.StatusCode == http.StatusUnauthorized && !isProxied(path) {
		cl.Refused()
	}
	return resp, err
}

func (h *Handler) logStore(cl cache.Caller, r record, err error) {
	if err != nil {
		h.cfg.Logf("discovery: store: %s of %s: %v", r.Path, cl.Identity(), err)
	}
}

// relay passes on an answer that is not to be kept. On an error it has written nothing.
func relay(w http.ResponseWriter, resp *http.Response) error {
	body := io.Reader(resp.Body)
	h := resp.Header.Clone()
	if h.Get("Content-Encoding") == "gzip" { // asked for here, not by the client
		h.Del("Content-Encoding")
		h.Del("Content-Length")
		zr, err := gzip.NewReader(resp.Body)
		if err != nil {
			return err
		}
		body = zr
	}
	for _, k := range []string{"Connection", "Keep-Alive", "Transfer-Encoding", "Trailer", "Upgrade"} {
		h.Del(k)
	}
	for k, v := range h {
		w.Header()[k] = v
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, body)
	return nil
}
