package cache

import (
	"context"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer/streaming"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/utils/ptr"
)

// View is how clients see the objects of some built-in resources; what is stored stays as the
// apiserver sent it. Views are comparable.
type View interface {
	// Covers reports whether gvr's objects may look different.
	Covers(gvr schema.GroupVersionResource) bool
	// Apply is obj as seen. Objects are shared: it returns a copy to change one.
	Apply(obj runtime.Object) runtime.Object
	// Same reports whether a change from a to b, both as seen, is none to clients.
	Same(a, b runtime.Object) bool
}

// ByClient is a View that depends on the client.
type ByClient interface {
	View
	// For is the View of gvr that id has, nil if its objects look as they are.
	For(id Identity, gvr schema.GroupVersionResource) View
}

// viewed is what clients see objects by at present, and a context that ends with it.
type viewed struct {
	base  View          // nil for none
	shown *shownReports // nil for none
	ctx   context.Context
	end   context.CancelFunc
	// rv is the lowest of the consistent lists since this view began, 0 before there was one:
	// what clients hold of before it may be as seen in another view.
	rv atomic.Uint64
}

func newViewed(base View, shown *shownReports) *viewed {
	ctx, end := context.WithCancel(context.Background())
	return &viewed{base: base, shown: shown, ctx: ctx, end: end}
}

// of is how client id sees gvr's objects, nil for as they are.
func (v *viewed) of(id Identity, gvr schema.GroupVersionResource) View {
	base := v.base
	if by, ok := base.(ByClient); ok {
		base = by.For(id, gvr)
	}
	if v.shown != nil && mayBeReported(id, gvr) {
		return reportedView{base, v.shown}
	}
	if base != nil && base.Covers(gvr) {
		return base
	}
	return nil
}

// listed notes obj, a consistent list or its bookmark, that was asked for since v began.
func (v *viewed) listed(obj runtime.Object) {
	rv, err := objectRV(obj)
	for err == nil {
		// Lower is as good, and it is all there is once the apiserver's store went back.
		if have := v.rv.Load(); (have != 0 && have <= rv) || v.rv.CompareAndSwap(have, rv) {
			return
		}
	}
}

// consistent makes q, of a list or of a watch with initial events, ask for the present objects
// if the answer could be older than v's rv, and reports whether q does: a watch from such an
// answer is not resumable, and a reflector would list the same again.
func (v *viewed) consistent(q url.Values) bool {
	rv, match := q.Get("resourceVersion"), q.Get("resourceVersionMatch")
	at, err := parseRV(rv)
	paged := match == "" && at != 0 && q.Get("limit") != "" && q.Get("limit") != "0" // it means Exact
	if q.Get("continue") != "" || match == string(metav1.ResourceVersionMatchExact) || paged || (rv != "" && err != nil) {
		return false
	}
	if first := v.rv.Load(); first == 0 || at < first {
		q.Del("resourceVersion")
		if !q.Has("sendInitialEvents") { // which must have a match
			q.Del("resourceVersionMatch")
		}
	}
	return q.Get("resourceVersion") == ""
}

// resumable reports whether a watch with opts can go on in v: it begins with the whole set, or
// after what was listed in v. A client that holds just rv from an earlier view is not told apart.
func (v *viewed) resumable(opts *metainternalversion.ListOptions) bool {
	rv, err := parseRV(opts.ResourceVersion)
	if err != nil || rv == 0 || ptr.Deref(opts.SendInitialEvents, false) {
		return true
	}
	first := v.rv.Load()
	return first != 0 && rv >= first
}

// errViewChanged ends watches that cannot follow a change of the view.
var errViewChanged = apierrors.NewResourceExpired("the node's view of the objects changed")

// SetView changes how clients see objects. Watches get those that look different again, as
// modified, at the resourceVersion they had: a handler that ignores such a change misses it.
// Watches that are passed through end, for the client to list again.
func (c *Cache) SetView(v View) {
	c.changeView(func(_ View, shown *shownReports) (View, *shownReports) { return v, shown })
}

// changeView is SetView for either part of what clients see objects by.
func (c *Cache) changeView(change func(View, *shownReports) (View, *shownReports)) {
	c.mu.Lock()
	old := c.viewed.Load()
	base, shown := change(old.base, old.shown)
	if base == old.base && shown == old.shown {
		c.mu.Unlock()
		return
	}
	c.viewed.Store(newViewed(base, shown))
	sels := slices.Collect(maps.Values(c.sels))
	c.mu.Unlock()
	old.end()
	for _, s := range sels {
		s.changeView()
	}
}

// view is viewed.of at present.
func (c *Cache) view(id Identity, gvr schema.GroupVersionResource) View {
	return c.viewed.Load().of(id, gvr)
}

// filtered is obj in view v, nil for none.
func filtered(v View, obj runtime.Object) runtime.Object {
	if v == nil {
		return obj
	}
	return v.Apply(obj)
}

// seen is obj, which ch stored, in view v, and whether clients see a change.
func seen(v View, ch change, obj runtime.Object) (runtime.Object, bool) {
	obj = filtered(v, obj)
	if v == nil || ch.Old == nil || ch.Type == watch.Deleted {
		return obj, true
	}
	old, err := decode(ch.Old)
	return obj, err != nil || !v.Same(v.Apply(old), obj)
}

// readResource is the resource a GET is of, its path read as the apiserver does: an empty
// namespace is all of them. Subresources but the status are something else.
func readResource(r *http.Request) (schema.GroupVersionResource, bool) {
	gv, parts, ok := splitPath(r.URL.Path)
	if ok && parts[0] == "watch" { // the deprecated form
		parts = parts[1:]
	}
	if len(parts) > 2 && parts[0] == "namespaces" {
		parts = parts[2:]
	}
	if r.Method != http.MethodGet || !ok || len(parts) == 0 || (len(parts) > 2 && parts[2] != "status") {
		return schema.GroupVersionResource{}, false
	}
	return gv.WithResource(parts[0]), true
}

// filters returns the resource r reads and what cl sees it by, if that changes its objects.
func (c *Cache) filters(cl *client, r *http.Request) (schema.GroupVersionResource, *viewed, bool) {
	gvr, ok := readResource(r)
	v := c.viewed.Load()
	return gvr, v, ok && v.of(cl.id, gvr) != nil
}

// withoutTables is r not accepting Tables, whose cells cannot be filtered: kubectl then prints
// the objects itself.
func withoutTables(r *http.Request) (*http.Request, error) {
	accept := strings.Join(r.Header.Values("Accept"), ",")
	if !strings.Contains(accept, "as=Table") {
		return r, nil
	}
	ranges := slices.DeleteFunc(strings.Split(accept, ","), func(s string) bool { return strings.Contains(s, "as=Table") })
	if len(ranges) == 0 {
		return r, errNotAcceptable
	}
	r = r.Clone(r.Context())
	r.Header.Set("Accept", strings.Join(ranges, ","))
	return r, nil
}

var errNotAcceptable = apierrors.NewGenericServerResponse(http.StatusNotAcceptable, verbGet, schema.GroupResource{}, "",
	"of this resource only objects, lists and their metadata are served, in JSON or protobuf", 0, true)

// serveFiltered passes a read of objects the view covers through, and filters the answer.
func (c *Cache) serveFiltered(w http.ResponseWriter, r *http.Request, cl *client, gvr schema.GroupVersionResource, present *viewed) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	q := r.URL.Query()
	opts, err := listOptions(q)
	if err != nil {
		writeStatus(w, r, apierrors.NewBadRequest(err.Error()))
		return
	}
	initial := ptr.Deref(opts.SendInitialEvents, false)
	// A get may ask for the present object as well: it does no harm.
	consistent := (initial || !watches(r, opts)) && present.consistent(q)
	resp, err := c.sendRead(ctx, cl, r, q)
	if err != nil {
		c.passthroughFailed(w, r, cl, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		writeStatus(w, r, statusError(resp))
		return
	}
	ct := resp.Header.Get("Content-Type")
	switch mt, params, _ := mime.ParseMediaType(ct); {
	case mt != mediaProto:
		err = fmt.Errorf("cannot filter an answer in %q", ct)
	case params["stream"] == verbWatch && !present.resumable(opts):
		err = errViewChanged
	case params["stream"] == verbWatch:
		defer context.AfterFunc(present.ctx, cancel)()
		defer context.AfterFunc(c.ctx, cancel)()
		err = serveFilteredWatch(w, r, resp, present, present.of(cl.id, gvr), consistent)
	default:
		err = c.serveFilteredRead(w, r, cl.id, resp, gvr, present, consistent)
	}
	switch {
	case isStatus(err):
		writeStatus(w, r, err)
	case err != nil:
		c.passthroughFailed(w, r, cl, err)
	}
}

// watches reports whether r is a watch.
func watches(r *http.Request, opts *metainternalversion.ListOptions) bool {
	_, parts, _ := splitPath(r.URL.Path)
	return opts.Watch || parts[0] == "watch"
}

// sendRead sends a client's read upstream with query q, asking for protobuf, with only the
// headers that may matter: an Upgrade would bring a watch by WebSocket.
func (c *Cache) sendRead(ctx context.Context, cl *client, r *http.Request, q url.Values) (*http.Response, error) {
	u := *r.URL
	u.RawQuery = q.Encode()
	req := (&http.Request{Method: http.MethodGet, URL: &u, Header: http.Header{}}).WithContext(ctx)
	(&httputil.ProxyRequest{In: r, Out: req}).SetURL(c.cfg.Server) // the path as newProxy sends it
	for k, v := range r.Header {
		if k == "User-Agent" || strings.HasPrefix(k, impersonatePrefix) {
			req.Header[k] = v
		}
	}
	req.Header.Set("Accept", mediaProto)
	return c.send(cl, req)
}

// serveFilteredRead answers the object or list in resp. It returns an error having written nothing.
func (c *Cache) serveFilteredRead(w http.ResponseWriter, r *http.Request, id Identity, resp *http.Response, gvr schema.GroupVersionResource,
	present *viewed, consistent bool) error {
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	obj, err := decode(data)
	if err != nil {
		return err
	}
	req := &request{id: id, verb: verbGet, gvr: gvr}
	if meta.IsListType(obj) {
		req.verb = verbList
		if consistent {
			present.listed(obj)
		}
	}
	var ok bool
	if req.target, ok = negotiate(r.Header.Get("Accept"), req.verb, true); !ok {
		return errNotAcceptable
	}
	if obj, err = c.answer(req, obj); err != nil {
		return err
	}
	return writeEncoded(w, req.target, req.verb, http.StatusOK, obj)
}

// serveFilteredWatch answers the events in resp until it ends, or the view does: the client then
// lists again. It returns an error having written nothing.
func serveFilteredWatch(w http.ResponseWriter, r *http.Request, resp *http.Response, present *viewed, v View, consistent bool) error {
	t, ok := negotiate(r.Header.Get("Accept"), verbWatch, true)
	if !ok {
		return errNotAcceptable
	}
	dec, err := eventDecoder(resp)
	if err != nil {
		return err
	}
	defer dec.Close()
	write, flush := t.startWatch(w)
	last := map[string]runtime.Object{} // as sent
	for {
		typ, obj, err := nextSeen(dec, v, last)
		if err == nil && consistent && initialEnd(typ, obj) {
			present.listed(obj)
		}
		if err == nil && typ != watch.Error {
			obj, err = t.form(obj)
		}
		if err != nil {
			break
		}
		if write(typ, obj) != nil || flush() != nil {
			return nil
		}
	}
	if present.ctx.Err() != nil {
		_ = write(watch.Error, statusObject(errViewChanged))
	}
	return nil
}

// initialEnd reports whether an event is the bookmark that ends the initial ones.
func initialEnd(typ watch.EventType, obj runtime.Object) bool {
	acc, err := meta.Accessor(obj)
	return err == nil && typ == watch.Bookmark && acc.GetAnnotations()[metav1.InitialEventsAnnotationKey] == "true"
}

// nextSeen is the next event that clients see a change by. last holds the objects as sent: the
// first event of each is always sent, as what the client has of it is not known.
func nextSeen(dec streaming.Decoder, v View, last map[string]runtime.Object) (watch.EventType, runtime.Object, error) {
	for {
		var we metav1.WatchEvent
		if _, _, err := dec.Decode(nil, &we); err != nil {
			return "", nil, err
		}
		typ := watch.EventType(we.Type)
		obj, err := decode(we.Object.Raw)
		if err != nil || typ == watch.Bookmark || typ == watch.Error {
			return typ, obj, err
		}
		acc, err := meta.Accessor(obj)
		if err != nil {
			return "", nil, err
		}
		key := objectKey(acc.GetNamespace(), acc.GetName())
		obj = v.Apply(obj)
		if typ == watch.Deleted {
			delete(last, key)
		} else if prev, ok := last[key]; ok && v.Same(prev, obj) {
			continue
		} else {
			last[key] = obj
		}
		return typ, obj, nil
	}
}
