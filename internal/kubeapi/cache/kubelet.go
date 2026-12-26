package cache

import (
	"bytes"
	"context"
	"io"
	"net/http"

	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
)

// noteWritten notes what a client's write says of the objects stored for it.
func (c *Cache) noteWritten(resp *http.Response) error {
	r := resp.Request
	cl := r.Context().Value(clientKey{}).(*client)
	if r.Method == http.MethodGet || resp.StatusCode/100 != 2 {
		return nil
	}
	gv, parts, ok := splitPath(r.URL.Path)
	if !ok {
		return nil
	}
	// The object may exist now.
	sel := selector{Get: true, Group: gv.Group, Version: gv.Version}
	sel.Namespace, parts = splitNamespace(parts)
	if sel.Resource = parts[0]; len(parts) > 1 {
		sel.Name = parts[1]
	}
	if err := c.cfg.Store.dropMissing(string(cl.id), sel); err != nil {
		c.cfg.Logf("cache: %s of %s, written: %v", sel.path(), cl.id, err)
	}
	if cl.kubelet() && gv == storagev1.SchemeGroupVersion && sel.Resource == "csinodes" {
		return c.noteCSINode(resp, cl, sel)
	}
	return nil
}

// noteCSINode keeps the stored CSINode as the kubelet last wrote it. The kubelet reads it only
// when it starts, and exits if it then has to write it and cannot, as offline.
func (c *Cache) noteCSINode(resp *http.Response, cl *client, sel selector) error {
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(data))
	obj, _ := decode(data)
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
// volume's objects, and any other client's gets.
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
	} else if cl = c.credential(u.id); cl == nil || !u.sel.Get {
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
