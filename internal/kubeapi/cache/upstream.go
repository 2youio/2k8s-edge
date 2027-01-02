package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer/streaming"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"

	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// errOffline wraps a failure to reach the apiserver at all.
type errOffline struct{ err error }

func (e errOffline) Error() string { return "apiserver unreachable: " + e.err.Error() }
func (e errOffline) Unwrap() error { return e.err }

func isOffline(err error) bool {
	var o errOffline
	return errors.As(err, &o)
}

// errNoAPI is the apiserver's 404 to a list: it serves no such resource, as before its CRD is there.
type errNoAPI struct{ error }

func (e errNoAPI) Unwrap() error { return e.error }

func isNoAPI(err error) bool {
	var e errNoAPI
	return errors.As(err, &e)
}

// isStatus reports whether err has an API status, as the apiserver's own do.
func isStatus(err error) bool {
	var st apierrors.APIStatus
	return errors.As(err, &st)
}

// errorKind tells errors apart that are worth a log line each.
func errorKind(err error) string {
	if isOffline(err) {
		return "offline"
	}
	return "reason " + string(apierrors.ReasonForError(err))
}

// path is the apiserver path of a selector.
func (s selector) path() string {
	p := "/api/" + s.Version
	if s.Group != "" {
		p = "/apis/" + s.Group + "/" + s.Version
	}
	if s.Namespace != "" {
		p += "/namespaces/" + s.Namespace
	}
	p += "/" + s.Resource
	if s.Name != "" {
		p += "/" + s.Name
	}
	if s.Subresource != "" {
		p += "/" + s.Subresource
	}
	return p
}

// query is the selector's own query: its label and field selectors.
func (s selector) query() url.Values {
	q := url.Values{}
	if s.Labels != "" {
		q.Set("labelSelector", s.Labels)
	}
	if s.Fields != "" {
		q.Set("fieldSelector", s.Fields)
	}
	return q
}

// patience is how long upstream waits for an answer to begin or go on: longer
// in the background, with no client waiting, as requests may queue there.
func (c *Cache) patience(background bool) time.Duration {
	if background {
		return 6 * c.cfg.UpstreamTimeout
	}
	return c.cfg.UpstreamTimeout
}

// upstream gets sel with cl's credentials. Failing to reach the apiserver in
// time (see patience) is errOffline, answers other than 200 API errors.
func (c *Cache) upstream(ctx context.Context, cl *client, sel selector, q url.Values, background bool) (*http.Response, error) {
	h := http.Header{"Accept": {mediaJSON}}
	if builtinResources[sel.gvr()] {
		h.Set("Accept", storageAccept)
	}
	resp, err := c.get(ctx, cl, sel.path(), q, h, background)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		err := c.answeredError(cl, resp)
		// The header is the apiserver's, or an aggregated one's: a proxy on the way does not audit.
		if !sel.Get && resp.StatusCode == http.StatusNotFound && resp.Header.Get("Audit-Id") != "" {
			err = errNoAPI{err}
		}
		return nil, err
	}
	return resp, nil
}

// get gets path, escaped, with cl's credentials. Any answer is a response; failing to
// reach the apiserver in time is errOffline.
func (c *Cache) get(ctx context.Context, cl *client, path string, q url.Values, h http.Header, background bool) (*http.Response, error) {
	return c.do(ctx, cl, http.MethodGet, path, q, h, nil, background)
}

// do is get with a method and a body.
func (c *Cache) do(ctx context.Context, cl *client, method, path string, q url.Values, h http.Header, body io.Reader, background bool) (*http.Response, error) {
	if c.offline() {
		return nil, errOffline{errors.New("tunnel down")}
	}
	if !background && time.Now().UnixNano() < c.slowUntil.Load() {
		return nil, errOffline{errors.New("timed out a moment ago")}
	}
	u := c.cfg.Server.JoinPath(path)
	u.RawQuery = q.Encode()
	ctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header = h
	if req.UserAgent() == "" {
		req.Header.Set("User-Agent", userAgent)
	}
	patience := c.patience(background)
	timer := time.AfterFunc(patience, func() {
		if !background {
			c.slowUntil.Store(time.Now().Add(c.cfg.UpstreamTimeout / 2).UnixNano())
		}
		cancel()
	})
	resp, err := c.send(cl, req)
	if err != nil {
		timer.Stop()
		cancel()
		return nil, errOffline{err}
	}
	resp.Body = &timedBody{ReadCloser: resp.Body, timer: timer, patience: patience, cancel: cancel}
	return resp, nil
}

// timedBody cancels its request when a read brings nothing for patience.
type timedBody struct {
	io.ReadCloser
	timer    *time.Timer
	patience time.Duration // 0: no limit
	cancel   context.CancelFunc
}

// unlimit lifts the limit, for a watch: it may have nothing to say for long.
func (b *timedBody) unlimit() {
	b.timer.Stop()
	b.patience = 0
}

func (b *timedBody) Read(p []byte) (int, error) {
	if b.patience > 0 {
		b.timer.Reset(b.patience)
	}
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.timer.Stop()
	}
	return n, err
}

func (b *timedBody) Close() error {
	b.timer.Stop()
	defer b.cancel()
	return b.ReadCloser.Close()
}

// missing reports whether err is an answer that sel's object, or a list's API, does not exist. One about the path,
// or of a server on the way, does not name the object.
func missing(sel selector, err error) bool {
	if !sel.Get {
		return isNoAPI(err)
	}
	if sel.Subresource != "" || !apierrors.IsNotFound(err) {
		return false
	}
	d := statusObject(err).Details
	return d != nil && d.Name == sel.Name && d.Group == sel.Group && d.Kind == sel.Resource
}

// refusedRead drops what is stored for sel, and ends its watches, when cause says that id may not read it any more, or
// that the object is gone. It keeps the latter if recent, as the answer is not from an older state then, with since as
// selMeta.Since. It keeps too that there is no such API, unless there is a set of it.
func (c *Cache) refusedRead(id Identity, sel selector, recent bool, since uint64, cause error) {
	gone := missing(sel, cause)
	if !apierrors.IsForbidden(cause) && !gone && !(sel.Get && apierrors.IsNotFound(cause)) {
		return
	}
	err := func() error {
		switch {
		case gone && (recent || !sel.Get):
			return c.cfg.Store.markMissing(string(id), sel, since, false, c.usedNow())
		case gone:
			return c.cfg.Store.dropFound(string(id), sel.key())
		case sel.Get:
			return c.cfg.Store.drop(string(id), sel.key())
		}
		m, _, err := c.state(id, sel)
		if err == nil && m.Missing {
			return c.cfg.Store.drop(string(id), sel.key())
		}
		if err != nil || !m.stored() {
			return err
		}
		s, err := c.selection(id, sel)
		if err != nil {
			return err
		}
		return s.discard(cause)
	}()
	if err != nil {
		c.cfg.Logf("cache: %s of %s, refused: %v", sel.path(), id, err)
	}
}

// outdate ends what is in memory of selections the store dropped.
func (c *Cache) outdate(stale []storedSelection) {
	for _, o := range stale {
		s := c.loaded(o.id, o.sel)
		if s == nil {
			continue
		}
		if err := s.outdate(); err != nil {
			c.cfg.Logf("cache: dropping %s of %s: %v", o.sel.path(), o.id, err)
		}
	}
}

// answeredError is that of an answer to cl which is not a success.
func (c *Cache) answeredError(cl *client, resp *http.Response) error {
	if resp.StatusCode == http.StatusUnauthorized {
		c.refused(cl)
	}
	return statusError(resp)
}

// statusError turns a non-200 answer into an API error.
func statusError(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if obj, err := decode(data); err == nil {
		if st, ok := obj.(*metav1.Status); ok && st.Code != 0 {
			return apierrors.FromObject(st)
		}
	}
	retry, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
	return apierrors.NewGenericServerResponse(resp.StatusCode, "get", schema.GroupResource{}, "", string(data), retry, true)
}

// fetch gets and decodes an upstream answer.
func (c *Cache) fetch(ctx context.Context, cl *client, sel selector, q url.Values, background bool) (runtime.Object, error) {
	f := c.local.begin(sel)
	defer c.local.end(f)
	return c.fetchOf(ctx, f, cl, sel, q, background)
}

// fetchOf is fetch within a flight that has begun.
func (c *Cache) fetchOf(ctx context.Context, f *flight, cl *client, sel selector, q url.Values, background bool) (runtime.Object, error) {
	obj, err := c.fetched(ctx, cl, sel, q, background)
	c.local.read(f, obj, err, q.Get("resourceVersion") == "")
	return obj, err
}

func (c *Cache) fetched(ctx context.Context, cl *client, sel selector, q url.Values, background bool) (runtime.Object, error) {
	recent := q.Get("resourceVersion") == ""
	var since uint64
	if sel.Get && sel.Subresource == "" && recent { // before the request: what is stored meanwhile may be later than the answer
		var err error
		if since, _, err = c.cfg.Store.storedCopy(string(cl.id), sel); err != nil {
			c.cfg.Logf("cache: %s of %s: %v", sel.path(), cl.id, err) // the answer is good without
		}
	}
	resp, err := c.upstream(ctx, cl, sel, q, background)
	if err != nil {
		c.refusedRead(cl.id, sel, recent, since, err)
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errOffline{err}
	}
	return decode(data)
}

// authorize asks the apiserver whether cl may list sel. It returns the apiserver's resourceVersion, 0 if unknown.
func (c *Cache) authorize(ctx context.Context, cl *client, sel selector, background bool) (uint64, error) {
	q := sel.query()
	q.Set("limit", "1")
	list, err := c.fetch(ctx, cl, sel, q, background)
	if err != nil {
		return 0, err
	}
	rv, _ := objectRV(list)
	return rv, nil
}

// relist lists a list selection in the background and replaces its stored set.
func (c *Cache) relist(ctx context.Context, cl *client, s *selection) error {
	m, _ := s.state()
	obj, err := c.fetch(ctx, cl, s.sel, s.sel.query(), true)
	if err != nil {
		return err
	}
	rv, err := objectRV(obj)
	if err != nil {
		return err
	}
	return c.storeList(s, obj, rv, m.RV)
}

// storeList replaces s's set with a list answer at rv (see supersededBy for base).
func (c *Cache) storeList(s *selection, list runtime.Object, rv, base uint64) error {
	items, _, err := listItems(list)
	if err != nil {
		return err
	}
	stale, err := s.replace(list.GetObjectKind().GroupVersionKind(), items, rv, base)
	c.outdate(stale)
	return err
}

// reflect keeps s current from one upstream watch until ctx ends: it resumes
// from where its history ends and re-lists only when that is refused.
func (c *Cache) reflect(ctx context.Context, s *selection) {
	backoff := tunnel.Backoff{Min: c.cfg.MinBackoff, Max: c.cfg.MaxBackoff}
	var delay time.Duration
	var logged string    // the kind of error logged last
	var behind time.Time // since when no upstream watch opens that would bring the events up to a list
	for again := false; ; again = true {
		held, err := c.reflectOnce(ctx, s, again)
		if ctx.Err() != nil {
			return
		}
		switch {
		case held > 0 || s.ahead() == 0:
			behind = time.Time{}
		case behind.IsZero():
			behind = time.Now()
		case time.Since(behind) > behindFor:
			s.abandon(ctx)
			behind = time.Time{}
		}
		if held > max(delay, backoff.Min) { // not a failed attempt
			backoff.Reset()
			logged = ""
		}
		if err != nil {
			if kind := errorKind(err); kind != logged {
				c.cfg.Logf("cache: watch %s for %s: %v", s.sel.path(), s.id, err)
				logged = kind
			}
			if apierrors.IsForbidden(err) || (apierrors.IsUnauthorized(err) && c.credential(s.id) == nil) {
				s.refuse(ctx, err)
				return
			}
		}
		if c.offline() { // a try costs nothing: be there when the tunnel is back
			backoff.Reset()
		}
		delay = backoff.Next()
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

// behindFor is how long watches wait for the events up to a list if no upstream watch opens. Then their clients
// list again, without the tunnel from the cache.
const behindFor = time.Minute

// reflectOnce watches until the watch ends, and re-lists if it must. It returns how long the watch was open.
// With again, the apiserver may have gone back since the watch before.
func (c *Cache) reflectOnce(ctx context.Context, s *selection, again bool) (time.Duration, error) {
	cl := c.credential(s.id)
	if cl == nil {
		return 0, apierrors.NewUnauthorized("the apiserver no longer accepts the client's token")
	}
	if set := s.ahead(); again && set > 0 {
		current, err := c.authorize(ctx, cl, s.sel, true)
		if err != nil {
			s.ended(ctx, false, c.offline())
			return 0, err
		}
		if current < set { // only a watch from the set shows that the apiserver went back
			s.abandon(ctx)
		}
	}
	var held time.Duration
	timeout := wait.Jitter(c.cfg.WatchTimeout, 1)
	// The apiserver ends the watch, or this does if the connection died silently.
	wctx, cancel := context.WithTimeout(ctx, timeout+c.patience(true))
	defer cancel()
	resp, err := c.watchUpstream(wctx, cl, s, timeout)
	opened := err == nil
	if opened {
		since := time.Now()
		err = s.follow(wctx, resp)
		held = time.Since(since)
	}
	if apierrors.IsForbidden(err) {
		// Of the watch only, or of the set too, which then goes. The local watches end with it.
		_, _ = c.authorize(ctx, cl, s.sel, true)
		return held, err
	}
	lost := apierrors.IsGone(err) || apierrors.IsResourceExpired(err)
	jumped := s.ended(ctx, lost, opened || c.offline())
	// Too large: the apiserver's store went back, as after a restore.
	if lost || apierrors.HasStatusCause(err, metav1.CauseTypeResourceVersionTooLarge) {
		if jumped {
			more, err := c.reflectOnce(ctx, s, false) // the set is newer
			return max(held, more), err
		}
		if lerr := c.relist(ctx, cl, s); lerr != nil {
			return held, fmt.Errorf("re-listing after %v: %w", err, lerr)
		}
		s.abandon(ctx)
		return held, fmt.Errorf("re-listed after: %w", err)
	}
	return held, err
}

// watchUpstream opens an upstream watch where s's history ends.
func (c *Cache) watchUpstream(ctx context.Context, cl *client, s *selection, timeout time.Duration) (*http.Response, error) {
	q := s.sel.query()
	q.Set("watch", "true")
	q.Set("allowWatchBookmarks", "true")
	q.Set("resourceVersion", strconv.FormatUint(s.resume(), 10))
	q.Set("timeoutSeconds", strconv.Itoa(max(1, int(timeout.Seconds()))))
	resp, err := c.upstream(ctx, cl, s.sel, q, true)
	if err != nil {
		return nil, err
	}
	resp.Body.(*timedBody).unlimit()
	return resp, nil
}

// unusable is of an event that cannot be applied, as without a
// resourceVersion: the history cannot go on past it.
func unusable(err error) error {
	return apierrors.NewResourceExpired("unusable watch event: " + err.Error())
}

// eventDecoder reads the events of an upstream watch.
func eventDecoder(resp *http.Response) (streaming.Decoder, error) {
	mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return nil, err
	}
	info, ok := serializerFor(mt)
	if !ok || info.StreamSerializer == nil {
		return nil, fmt.Errorf("no watch decoder for %q", mt)
	}
	return streaming.NewDecoder(info.StreamSerializer.Framer.NewFrameReader(resp.Body), info.StreamSerializer.Serializer), nil
}

// follow applies an upstream watch's events to s until it ends.
func (s *selection) follow(ctx context.Context, resp *http.Response) error {
	defer resp.Body.Close()
	dec, err := eventDecoder(resp)
	if err != nil {
		return err
	}
	defer dec.Close()
	for {
		var we metav1.WatchEvent
		if _, _, err := dec.Decode(nil, &we); err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil
			}
			return errOffline{err}
		}
		obj, err := decode(we.Object.Raw)
		if err != nil {
			return unusable(err)
		}
		switch typ := watch.EventType(we.Type); typ {
		case watch.Added, watch.Modified, watch.Deleted:
			s.c.local.event(s.sel, obj, typ == watch.Deleted)
			err = s.apply(ctx, typ, obj)
		case watch.Bookmark:
			rv, rerr := objectRV(obj)
			if rerr != nil {
				return unusable(rerr)
			}
			err = s.bookmark(ctx, rv)
		case watch.Error:
			err = apierrors.FromObject(obj)
		}
		if err != nil {
			return err
		}
	}
}

// sendBody sends r with body upstream, as the client's own, and reads the answer.
func (c *Cache) sendBody(r *http.Request, cl *client, body []byte) (*http.Response, []byte, error) {
	h := http.Header{}
	for _, k := range []string{"Accept", "Content-Type", "User-Agent"} { // the last names the field manager
		h[k] = r.Header[k]
	}
	resp, err := c.do(r.Context(), cl, r.Method, r.URL.EscapedPath(), r.URL.Query(), h, bytes.NewReader(body), false)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	return resp, answer, err
}

func copyAnswer(w http.ResponseWriter, resp *http.Response, answer []byte) {
	maps.Copy(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(answer)
}
