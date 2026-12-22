package cache

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"

	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
)

// noteWritten keeps the stored CSINode as the kubelet last wrote it. The kubelet reads it only
// when it starts, and exits if it then has to write it and cannot, as offline.
func (c *Cache) noteWritten(resp *http.Response) error {
	r := resp.Request
	cl := r.Context().Value(clientKey{}).(*client)
	if !cl.kubelet() || r.Method == http.MethodGet || resp.StatusCode/100 != 2 {
		return nil
	}
	gv, parts, ok := splitPath(r.URL.Path)
	if !ok || gv != storagev1.SchemeGroupVersion || parts[0] != "csinodes" {
		return nil
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(data))
	sel := selector{Get: true, Group: gv.Group, Version: gv.Version, Resource: parts[0]}
	if len(parts) > 1 {
		sel.Name = parts[1]
	}
	obj, _ := decode(data)
	if node, ok := obj.(*storagev1.CSINode); ok && err == nil && r.Method != http.MethodDelete {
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

// renewed reads an unused selection of the kubelet's again, and reports whether to keep it: the
// kubelet asks for a volume's objects once, but needs them again after a reboot. The node
// authorizer refuses them once no pod on the node uses them.
func (c *Cache) renewed(ctx context.Context, u storedSelection) bool {
	if !strings.HasPrefix(string(u.id), nodePrefix) || c.cfg.KubeletName == nil {
		return false
	}
	name, err := c.cfg.KubeletName()
	if err != nil {
		return true // no certificate to ask with
	}
	if string(u.id) != name {
		return false // the node's former name
	}
	obj, err := c.fetch(ctx, &client{id: u.id, standing: accepted}, u.sel, u.sel.query(), true)
	if err != nil {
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
