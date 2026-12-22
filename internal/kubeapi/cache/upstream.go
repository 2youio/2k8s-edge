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

// transport returns the RoundTripper carrying cl's credentials upstream.
func (c *Cache) transport(cl *client) http.RoundTripper {
	if cl.kubelet() {
		return c.cfg.KubeletTransport
	}
	return c.cfg.Transport
}

// upstream sends a GET with cl's credentials; transport failures are errOffline.
func (c *Cache) upstream(ctx context.Context, cl *client, path string, q url.Values) (*http.Response, error) {
	if c.offline() {
		return nil, errOffline{errors.New("tunnel down")}
	}
	u := *c.cfg.Server
	u.Path, u.RawQuery = singleSlash(u.Path, path), q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", storageAccept)
	req.Header.Set("User-Agent", userAgent)
	if !cl.kubelet() {
		req.Header.Set("Authorization", "Bearer "+cl.token)
	}
	resp, err := c.transport(cl).RoundTrip(req)
	if err != nil {
		return nil, errOffline{err}
	}
	return resp, nil
}

func singleSlash(base, p string) string {
	for len(base) > 0 && base[len(base)-1] == '/' {
		base = base[:len(base)-1]
	}
	return base + p
}

func mediaTypeOf(h http.Header) string {
	mt, _, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil {
		return mediaJSON
	}
	return mt
}

// statusError turns a non-200 answer into an API error.
func statusError(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if obj, err := decode(data, mediaTypeOf(resp.Header)); err == nil {
		if st, ok := obj.(*metav1.Status); ok && st.Code != 0 {
			return &apierrors.StatusError{ErrStatus: *st}
		}
	}
	return apierrors.NewGenericServerResponse(resp.StatusCode, "get", schema.GroupResource{}, "", string(data), 0, false)
}

// fetch gets and decodes an upstream answer.
func (c *Cache) fetch(ctx context.Context, cl *client, path string, q url.Values) (runtime.Object, error) {
	resp, err := c.upstream(ctx, cl, path, q)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errOffline{err}
	}
	c.accepted(cl)
	return decode(data, mediaTypeOf(resp.Header))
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
	return s.replace(typeMeta(list), items, rv)
}

func typeMeta(obj runtime.Object) metav1.TypeMeta {
	apiVersion, kind := obj.GetObjectKind().GroupVersionKind().ToAPIVersionAndKind()
	return metav1.TypeMeta{APIVersion: apiVersion, Kind: kind}
}

// reflect keeps s current from one upstream watch until ctx ends: it resumes
// from the set's resourceVersion and re-lists only on 410 Gone.
func (c *Cache) reflect(ctx context.Context, s *selection) {
	backoff := c.cfg.MinBackoff
	for ctx.Err() == nil {
		err := c.reflectOnce(ctx, s)
		if err == nil {
			backoff = c.cfg.MinBackoff
			continue
		}
		if ctx.Err() != nil {
			return
		}
		var st apierrors.APIStatus
		if errors.As(err, &st) && st.Status().Code == http.StatusForbidden {
			status := st.Status()
			s.fail(&status)
		}
		c.cfg.Logf("cache: watch %s for %s: %v", s.key, s.id, err)
		wait := backoff/2 + rand.N(backoff/2+1)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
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
		c.cfg.Logf("cache: %s for %s: %v; re-listing", s.key, s.id, err)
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
	if resp.StatusCode != http.StatusOK {
		return statusError(resp)
	}
	c.accepted(cl)
	mt := mediaTypeOf(resp.Header)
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
		obj, err := decode(we.Object.Raw, mt)
		if err != nil {
			return err
		}
		switch typ := watch.EventType(we.Type); typ {
		case watch.Added, watch.Modified, watch.Deleted:
			err = s.apply(typ, obj)
		case watch.Bookmark:
			_, rvs, kerr := objectKey(obj)
			if kerr != nil {
				return kerr
			}
			rv, perr := parseRV(rvs)
			if perr != nil {
				return perr
			}
			err = s.bookmark(rv)
		case watch.Error:
			if st, ok := obj.(*metav1.Status); ok {
				return &apierrors.StatusError{ErrStatus: *st}
			}
			return fmt.Errorf("watch error event of %T", obj)
		}
		if err != nil {
			return err
		}
	}
}
