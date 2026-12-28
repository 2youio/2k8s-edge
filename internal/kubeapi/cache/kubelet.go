package cache

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"

	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// noteWritten notes what a client's write says of the objects stored for it.
func (c *Cache) noteWritten(resp *http.Response) error {
	r := resp.Request
	cl := r.Context().Value(clientKey{}).(*client)
	if f, ok := r.Context().Value(flightKey{}).(*flight); ok {
		if err := c.local.answered(resp, f); err != nil {
			return err
		}
	}
	if r.Method == http.MethodGet || resp.StatusCode/100 != 2 || r.URL.Query().Has("dryRun") {
		return nil
	}
	sel, sub, ok := objectPath(r.URL.Path)
	if !ok {
		return nil
	}
	var err error
	switch {
	case r.Method == http.MethodPost && sel.Name == "":
		if err := c.noteCreated(resp, cl, sel); err != nil {
			return err
		}
	case r.Method == http.MethodDelete && sel.Name != "" && sub == "":
		err = errors.Join(c.cfg.Store.dropMissing(string(cl.id), sel), c.cfg.Store.drop(string(cl.id), sel.key()))
	default: // the object may exist now
		err = c.cfg.Store.dropMissing(string(cl.id), sel)
	}
	if err != nil {
		c.cfg.Logf("cache: %s of %s, written: %v", sel.path(), cl.id, err)
	}
	if c.cfg.OfflineWrites.Refreshes(sel.gvr().GroupResource()) {
		if _, err := answeredObject(resp); err != nil { // first: the connection may break meanwhile
			return err
		}
		if err := c.refreshLists(r.Context(), cl, sel.gvr().GroupResource()); err != nil {
			c.cfg.Logf("cache: lists of %s of %s, after a write: %v", sel.Resource, cl.id, err)
		}
	}
	if cl.kubelet() && sel.gvr() == storagev1.SchemeGroupVersion.WithResource("csinodes") {
		return c.noteCSINode(resp, cl, sel)
	}
	return nil
}

// refreshLists reads the lists of gr again that are stored for cl, so that they have what cl has just written.
func (c *Cache) refreshLists(ctx context.Context, cl *client, gr schema.GroupResource) error {
	lists, err := c.candidates(cl.id, func(m selMeta) bool {
		return !m.Selector.Get && m.stored() && m.Selector.gvr().GroupResource() == gr
	})
	if err != nil {
		return err
	}
	// Also if the client leaves meanwhile: the write is done.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.cfg.UpstreamTimeout/2)
	defer cancel()
	errs := make([]error, len(lists))
	var wg sync.WaitGroup
	for i, m := range lists { // at once: a long one is not to take the time of the others
		wg.Go(func() {
			own := *cl // its standing may change
			obj, err := c.fetch(ctx, &own, m.Selector, m.Selector.query(), false)
			if err == nil {
				err = c.storeRead(cl.id, m.Selector, obj, m.RV)
			}
			errs[i] = err
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// noteCreated keeps an object that its client looked for in vain and then created: when it starts
// again, maybe offline, it looks for it again.
func (c *Cache) noteCreated(resp *http.Response, cl *client, sel selector) error {
	marked, err := c.cfg.Store.hasMissing(string(cl.id), sel)
	if err != nil || !marked { // most clients create without looking
		return nil
	}
	obj, rerr := answeredObject(resp)
	_, partial := obj.(*metav1.PartialObjectMetadata)
	if acc, err := meta.Accessor(obj); err == nil && rerr == nil {
		sel.Name = acc.GetName() // without one, as in a Table, it may be any object
	}
	if sel.Name != "" && !partial {
		if m, err := c.cfg.Store.meta(string(cl.id), sel.key()); err == nil && m.Missing {
			_ = c.storeRead(cl.id, sel, obj, 0) // the answer is good without
		}
	}
	if err := c.cfg.Store.dropMissing(string(cl.id), sel); err != nil {
		c.cfg.Logf("cache: %s of %s, created: %v", sel.path(), cl.id, err)
	}
	return rerr
}

// answeredObject returns the object in resp, nil if there is none, and leaves resp to be read again.
func answeredObject(resp *http.Response) (runtime.Object, error) {
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	obj, _ := decode(data)
	return obj, nil
}

// noteCSINode keeps the stored CSINode as the kubelet last wrote it. The kubelet reads it only
// when it starts, and exits if it then has to write it and cannot, as offline.
func (c *Cache) noteCSINode(resp *http.Response, cl *client, sel selector) error {
	obj, err := answeredObject(resp)
	if node, ok := obj.(*storagev1.CSINode); ok && err == nil && resp.Request.Method != http.MethodDelete {
		sel.Name = node.Name
		m, merr := c.cfg.Store.meta(string(cl.id), sel.key())
		if merr == nil && c.storeRead(cl.id, sel, node, m.RV) == nil {
			return nil
		}
	}
	// Better none than an old one: the kubelet waits for it.
	if derr := c.cfg.Store.drop(string(cl.id), sel.key()); derr != nil {
		c.cfg.Logf("cache: dropping %s of %s: %v", sel.path(), cl.id, derr)
	}
	return err
}

// renewed reads an unused selection again that is needed after a reboot though its client asks
// for it only when it starts, and reports whether to keep it: those of the kubelet, as a
// volume's objects, and any other client's gets and what it found missing.
func (c *Cache) renewed(ctx context.Context, u storedSelection) bool {
	var cl *client
	if _, ok := u.id.node(); ok && c.cfg.KubeletName != nil {
		name, err := c.cfg.KubeletName()
		if err != nil {
			return true // no certificate to ask with
		}
		if string(u.id) != name {
			return false // the node's former name
		}
		cl = &client{id: u.id, standing: accepted}
	} else if cl = c.credential(u.id); cl == nil || !(u.sel.Get || u.missing) {
		return false
	}
	obj, err := c.fetch(ctx, cl, u.sel, u.sel.query(), true)
	if u.missing && missing(u.sel, err) {
		c.touch(u.id, u.sel)
		return true
	}
	if err != nil {
		// The node authorizer refuses objects that no pod on the node uses any more.
		return !apierrors.IsForbidden(err) && !apierrors.IsNotFound(err)
	}
	if !u.sel.Get && meta.LenList(obj) == 0 {
		return false
	}
	if err := c.storeRead(u.id, u.sel, obj, u.rv); err != nil {
		return false
	}
	c.touch(u.id, u.sel)
	return true
}
