package discovery

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/munnerz/goautoneg"

	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
)

// gzipWriters are kept, as each takes about 1 MB and a client reads some 60 small documents at once.
var gzipWriters = sync.Pool{New: func() any { return gzip.NewWriter(nil) }}

// readDocument reads the apiserver's 200 answer into d, whose Path and Accept
// are set. Only the compressed body is ever held in memory.
func readDocument(resp *http.Response, d record) (document, error) {
	sum := sha256.New()
	var buf bytes.Buffer
	var err error
	if resp.Header.Get("Content-Encoding") == "gzip" {
		var zr *gzip.Reader
		if zr, err = gzip.NewReader(io.TeeReader(resp.Body, &buf)); err == nil {
			d.Size, err = io.Copy(sum, zr)
		}
	} else {
		zw := gzipWriters.Get().(*gzip.Writer)
		defer func() { zw.Reset(nil); gzipWriters.Put(zw) }()
		zw.Reset(&buf)
		if d.Size, err = io.Copy(io.MultiWriter(sum, zw), resp.Body); err == nil {
			err = zw.Close()
		}
	}
	if err != nil {
		return document{}, err
	}
	h := resp.Header
	d.ContentType, d.ETag, d.LastModified = h.Get("Content-Type"), h.Get("ETag"), h.Get("Last-Modified")
	d.Vary, d.CacheControl = strings.Join(h.Values("Vary"), ", "), h.Get("Cache-Control")
	d.Body, d.Fetched = hex.EncodeToString(sum.Sum(nil)), time.Now().UnixNano()
	return document{d, buf.Bytes()}, nil
}

// hash is the ETag as in the query of an OpenAPI v3 path.
func (r record) hash() string { return strings.Trim(r.ETag, `"`) }

func (r record) setHeaders(h http.Header, hash string) {
	for k, v := range map[string]string{"Content-Type": r.ContentType, "ETag": r.ETag,
		"Last-Modified": r.LastModified, "Vary": r.Vary, "Cache-Control": r.CacheControl} {
		if v != "" {
			h.Set(k, v)
		}
	}
	if hash != "" && r.ETag != "" { // as the apiserver: what a hash names never changes
		h.Set("Cache-Control", "public, immutable")
		h.Set("Expires", time.Now().UTC().AddDate(1, 0, 0).Format(http.TimeFormat))
	}
}

// write answers r, which asked for hash if that is not "", with doc.
func (h *Handler) write(w http.ResponseWriter, r *http.Request, cl cache.Caller, doc document, hash string) error {
	hdr := w.Header()
	if hash != "" && doc.ETag != "" && hash != doc.hash() {
		doc.setHeaders(hdr, "")
		hdr.Del("Last-Modified")
		u := url.URL{Path: doc.Path, RawQuery: url.Values{"hash": {doc.hash()}}.Encode()}
		http.Redirect(w, r, u.String(), http.StatusMovedPermanently)
		return nil
	}
	if matchesETag(r.Header.Values("If-None-Match"), doc.ETag) {
		doc.setHeaders(hdr, hash)
		hdr.Del("Content-Type")
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	if doc.gz == nil {
		var err error
		if doc.gz, err = h.store.body(doc.Body); err != nil || doc.gz == nil {
			err = cmp.Or(err, errNoBody)
			cl.Fail(w, r, err)
			return err
		}
	}
	body, size := io.Reader(bytes.NewReader(doc.gz)), int64(len(doc.gz))
	if acceptsGzip(r.Header) {
		hdr.Set("Content-Encoding", "gzip")
	} else {
		zr, err := gzip.NewReader(body)
		if err != nil {
			cl.Fail(w, r, err)
			return err
		}
		body, size = zr, doc.Size
	}
	doc.setHeaders(hdr, hash)
	hdr.Set("Content-Length", strconv.FormatInt(size, 10))
	_, err := io.Copy(w, body)
	return err
}

func matchesETag(ifNoneMatch []string, etag string) bool {
	if etag == "" {
		return false
	}
	for t := range strings.SplitSeq(strings.Join(ifNoneMatch, ","), ",") {
		if t = strings.TrimSpace(t); t == "*" || strings.TrimPrefix(t, "W/") == strings.TrimPrefix(etag, "W/") {
			return true
		}
	}
	return false
}

func acceptsGzip(h http.Header) bool {
	for enc := range strings.SplitSeq(strings.Join(h.Values("Accept-Encoding"), ","), ",") {
		name, q, _ := strings.Cut(strings.ReplaceAll(enc, " ", ""), ";q=")
		if weight, err := strconv.ParseFloat(q, 64); strings.EqualFold(name, "gzip") && (err != nil || weight > 0) {
			return true
		}
	}
	return false
}

// preferred picks the record that accept likes best, of those stored for a path
// under other Accept headers.
func preferred(accept string, stored []record) (record, bool) {
	if strings.TrimSpace(accept) == "" {
		accept = "*/*"
	}
	for _, want := range goautoneg.ParseAccept(accept) {
		if want.Q == 0 {
			continue
		}
		for _, r := range stored {
			if have := goautoneg.ParseAccept(r.ContentType); len(have) == 1 && satisfies(have[0], want) {
				return r, true
			}
		}
	}
	return record{}, false
}

// satisfies reports whether an answer of type have is one of those want names.
func satisfies(have, want goautoneg.Accept) bool {
	// OpenAPI's protobuf types have an @ in Accept where Content-Type has a dot.
	if sub := strings.ReplaceAll(want.SubType, "@", "."); (want.Type != "*" && want.Type != have.Type) || (sub != "*" && sub != have.SubType) {
		return false
	}
	for _, p := range []string{"g", "v", "as"} { // the form, as of aggregated discovery
		if want.Params[p] != have.Params[p] {
			return false
		}
	}
	return true
}
