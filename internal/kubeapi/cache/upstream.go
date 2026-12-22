package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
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
)

// errOffline wraps a failure to reach the apiserver at all.
type errOffline struct{ err error }

func (e errOffline) Error() string { return "apiserver unreachable: " + e.err.Error() }
func (e errOffline) Unwrap() error { return e.err }

func isOffline(err error) bool {
	var o errOffline
	return errors.As(err, &o)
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
	if c.offline() {
		return nil, errOffline{errors.New("tunnel down")}
	}
	if !background && time.Now().UnixNano() < c.slowUntil.Load() {
		return nil, errOffline{errors.New("timed out a moment ago")}
	}
	u := c.cfg.Server.JoinPath(sel.path())
	u.RawQuery = q.Encode()
	ctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Accept", mediaJSON)
	if builtinResources[sel.gvr()] {
		req.Header.Set("Accept", storageAccept)
	}
	req.Header.Set("User-Agent", userAgent)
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
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized {
			c.refused(cl)
		}
		return nil, statusError(resp)
	}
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
	return b.ReadCloser.Read(p)
}

func (b *timedBody) Close() error {
	b.timer.Stop()
	defer b.cancel()
	return b.ReadCloser.Close()
}

// refusedRead drops what is stored for sel when the apiserver's err says that
// id may not read it any more, or that the object is gone.
func (c *Cache) refusedRead(id Identity, sel selector, err error) {
	if !apierrors.IsForbidden(err) && !(sel.Get && apierrors.IsNotFound(err)) {
		return
	}
	c.discard(id, sel, err)
}

// discard drops what is stored for id's sel, ending its watches with cause.
func (c *Cache) discard(id Identity, sel selector, cause error) {
	err := func() error {
		if sel.Get {
			return c.cfg.Store.drop(string(id), sel.key())
		}
		if m, _, err := c.state(id, sel); err != nil || !m.stored() {
			return err
		}
		s, err := c.selection(id, sel)
		if err != nil {
			return err
		}
		return s.discard(cause)
	}()
	if err != nil {
		c.cfg.Logf("cache: dropping %s of %s: %v", sel.path(), id, err)
	}
}

// outdate ends what is in memory of selections the store dropped.
func (c *Cache) outdate(stale []storedSelection) {
	for _, o := range stale {
		c.mu.Lock()
		s := c.sels[selKey{o.id, o.sel.key()}]
		c.mu.Unlock()
		if s != nil {
			s.outdate(o.rv)
		}
	}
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
	resp, err := c.upstream(ctx, cl, sel, q, background)
	if err != nil {
		c.refusedRead(cl.id, sel, err)
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errOffline{err}
	}
	return decode(data)
}

// authorize asks the apiserver whether cl may list sel.
func (c *Cache) authorize(ctx context.Context, cl *client, sel selector, background bool) error {
	q := sel.query()
	q.Set("limit", "1")
	_, err := c.fetch(ctx, cl, sel, q, background)
	return err
}

// relist lists a list selection in the background and replaces its stored set.
func (c *Cache) relist(ctx context.Context, cl *client, s *selection) error {
	m, _ := s.state()
	obj, err := c.fetch(ctx, cl, s.sel, s.sel.query(), true)
	if err != nil {
		return err
	}
	return c.storeList(s, obj, m.RV)
}

// storeList replaces s's set with a list answer (see supersededBy for base).
func (c *Cache) storeList(s *selection, list runtime.Object, base uint64) error {
	rv, err := objectRV(list)
	if err != nil {
		return err
	}
	items, _, err := listItems(list)
	if err != nil {
		return err
	}
	stale, err := s.replace(list.GetObjectKind().GroupVersionKind(), items, rv, base)
	c.outdate(stale)
	return err
}

// reflect keeps s current from one upstream watch until ctx ends: it resumes
// from the set's resourceVersion and re-lists only when that is refused.
func (c *Cache) reflect(ctx context.Context, s *selection) {
	backoff := c.cfg.MinBackoff
	for {
		start := time.Now()
		err := c.reflectOnce(ctx, s)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			c.cfg.Logf("cache: watch %s for %s: %v", s.sel.path(), s.id, err)
			if apierrors.IsForbidden(err) || (apierrors.IsUnauthorized(err) && c.credential(s.id) == nil) {
				s.refuse(err)
				return
			}
		}
		// One that held was not a failed attempt; one that only re-listed was.
		if time.Since(start) > backoff {
			backoff = c.cfg.MinBackoff
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff/2 + rand.N(backoff/2+1)):
		}
		backoff = min(2*backoff, c.cfg.MaxBackoff)
	}
}

func (c *Cache) reflectOnce(ctx context.Context, s *selection) error {
	cl := c.credential(s.id)
	if cl == nil {
		return apierrors.NewUnauthorized("the apiserver no longer accepts the client's token")
	}
	err := c.watchUpstream(ctx, cl, s)
	// Too large: the apiserver's store went back, as after a restore.
	if apierrors.IsGone(err) || apierrors.IsResourceExpired(err) ||
		apierrors.HasStatusCause(err, metav1.CauseTypeResourceVersionTooLarge) {
		c.cfg.Logf("cache: %s for %s: %v; re-listing", s.sel.path(), s.id, err)
		return c.relist(ctx, cl, s)
	}
	if apierrors.IsForbidden(err) {
		// Of the watch only, or of the set too, which then goes.
		_ = c.authorize(ctx, cl, s.sel, true)
	}
	return err
}

// watchUpstream applies one upstream watch stream to s until it ends.
func (c *Cache) watchUpstream(ctx context.Context, cl *client, s *selection) error {
	m, _ := s.state()
	q := s.sel.query()
	q.Set("watch", "true")
	q.Set("allowWatchBookmarks", "true")
	q.Set("resourceVersion", strconv.FormatUint(m.RV, 10))
	timeout := wait.Jitter(c.cfg.WatchTimeout, 1)
	q.Set("timeoutSeconds", strconv.Itoa(max(1, int(timeout.Seconds()))))
	// The apiserver ends it, or this does if the connection died silently.
	ctx, cancel := context.WithTimeout(ctx, timeout+c.patience(true))
	defer cancel()
	resp, err := c.upstream(ctx, cl, s.sel, q, true)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	resp.Body.(*timedBody).unlimit()
	mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return err
	}
	info, ok := serializerFor(mt)
	if !ok || info.StreamSerializer == nil {
		return fmt.Errorf("no watch decoder for %q", mt)
	}
	dec := streaming.NewDecoder(info.StreamSerializer.Framer.NewFrameReader(resp.Body), info.StreamSerializer.Serializer)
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
			return err
		}
		switch typ := watch.EventType(we.Type); typ {
		case watch.Added, watch.Modified, watch.Deleted:
			err = s.apply(typ, obj)
		case watch.Bookmark:
			var rv uint64
			if rv, err = objectRV(obj); err == nil {
				err = s.bookmark(rv)
			}
		case watch.Error:
			err = apierrors.FromObject(obj)
		}
		if err != nil {
			return err
		}
	}
}
