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

// upstream sends a GET with cl's credentials. Transport failures are
// errOffline, answers other than 200 API errors.
func (c *Cache) upstream(ctx context.Context, cl *client, path string, q url.Values) (*http.Response, error) {
	if c.offline() {
		return nil, errOffline{errors.New("tunnel down")}
	}
	u := c.cfg.Server.JoinPath(path)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", storageAccept)
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.send(cl, req)
	if err != nil {
		return nil, errOffline{err}
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, statusError(resp)
	}
	return resp, nil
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
func (c *Cache) fetch(ctx context.Context, cl *client, path string, q url.Values) (runtime.Object, error) {
	resp, err := c.upstream(ctx, cl, path, q)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errOffline{err}
	}
	return decode(data)
}

// relist lists a list selection upstream and replaces its stored set.
func (c *Cache) relist(ctx context.Context, cl *client, s *selection) error {
	obj, err := c.fetch(ctx, cl, s.sel.path(), s.sel.query())
	if err != nil {
		return err
	}
	return c.storeList(s, obj)
}

// storeList replaces s's set with a list answer.
func (c *Cache) storeList(s *selection, list runtime.Object) error {
	items, rvs, err := listItems(list)
	if err != nil {
		return err
	}
	rv, err := parseRV(rvs)
	if err != nil {
		return fmt.Errorf("list resourceVersion %q: %w", rvs, err)
	}
	return s.replace(list.GetObjectKind().GroupVersionKind(), items, rv)
}

// reflect keeps s current from one upstream watch until ctx ends: it resumes
// from the set's resourceVersion and re-lists only on 410 Gone.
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
			if apierrors.IsForbidden(err) {
				s.fail(statusObject(err))
			}
		}
		// A watch that held was not a failed attempt.
		if err == nil || time.Since(start) > backoff {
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
		return errors.New("no credential")
	}
	m, stored := s.snapshot()
	if !stored {
		return c.relist(ctx, cl, s)
	}
	err := c.watchUpstream(ctx, cl, s, m)
	if apierrors.IsGone(err) || apierrors.IsResourceExpired(err) {
		c.cfg.Logf("cache: %s for %s: %v; re-listing", s.sel.path(), s.id, err)
		return c.relist(ctx, cl, s)
	}
	return err
}

// watchUpstream applies one upstream watch stream to s until it ends.
func (c *Cache) watchUpstream(ctx context.Context, cl *client, s *selection, m selMeta) error {
	q := m.Selector.query()
	q.Set("watch", "true")
	q.Set("allowWatchBookmarks", "true")
	q.Set("resourceVersion", strconv.FormatUint(m.RV, 10))
	q.Set("timeoutSeconds", strconv.Itoa(300+rand.N(300)))
	resp, err := c.upstream(ctx, cl, m.Selector.path(), q)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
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
