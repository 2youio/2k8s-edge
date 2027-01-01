package cache

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"

	bolt "go.etcd.io/bbolt"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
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
	if r.Method == http.MethodGet {
		return nil
	}
	sel, sub, ok := objectPath(r.URL.Path)
	if !ok || isDryRun(r) {
		return nil
	}
	deleted := r.Method == http.MethodDelete && sub == ""
	exists := !deleted && (sub == "" || sub == "status") // the answer is the object, which may be new
	if resp.StatusCode/100 != 2 {
		if deleted && sel.Name != "" && resp.StatusCode == http.StatusNotFound {
			return c.noteDeletedBefore(resp, cl, sel)
		}
		return nil
	}
	var err error
	switch {
	case deleted && sel.Name == "":
		if err := c.noteDeletedAll(resp, cl, sel); err != nil {
			return err
		}
	case deleted:
		if err := c.noteDeleted(resp, cl, sel); err != nil {
			return err
		}
	case exists: // noted below
	default:
		err = c.cfg.Store.dropMissing(string(cl.id), sel)
	}
	if err != nil {
		c.cfg.Logf("cache: %s of %s, written: %v", sel.path(), cl.id, err)
	}
	if all := c.cfg.OfflineWrites.Refreshes(sel.gvr().GroupResource()); all || (deleted && sel.Name == "") {
		if _, err := readAnswer(resp); err != nil { // first: the connection may break meanwhile
			if exists {
				err = errors.Join(err, c.cfg.Store.dropMissing(string(cl.id), sel))
			}
			return err
		}
		if err := c.refreshLists(r.Context(), cl, sel.gvr().GroupResource(), all); err != nil {
			c.cfg.Logf("cache: lists of %s of %s, after a write: %v", sel.Resource, cl.id, err)
		}
	}
	if exists {
		if err := c.noteExists(resp, cl, sel); err != nil {
			return err
		}
	}
	if cl.kubelet() && sel.gvr() == storagev1.SchemeGroupVersion.WithResource("csinodes") {
		return c.noteCSINode(resp, cl, sel)
	}
	return nil
}

// refreshLists reads the lists of gr again that are stored for cl, so that they have what cl has just written: all,
// or those that no watch keeps current.
func (c *Cache) refreshLists(ctx context.Context, cl *client, gr schema.GroupResource, all bool) error {
	lists, err := c.candidates(cl.id, func(m selMeta) bool {
		if m.Selector.Get || !m.stored() || m.Selector.gvr().GroupResource() != gr {
			return false
		}
		if all {
			return true
		}
		_, live, err := c.state(cl.id, m.Selector)
		return err != nil || !live
	})
	if err != nil {
		return err
	}
	errs := make([]error, len(lists))
	var wg sync.WaitGroup
	for i, m := range lists { // at once: a long one is not to take the time of the others
		wg.Go(func() { errs[i] = c.readAgain(ctx, cl, m.Selector, m.RV) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// readAgain reads and stores sel, whose set is current at base, after a write of cl.
func (c *Cache) readAgain(ctx context.Context, cl *client, sel selector, base uint64) error {
	// Also if the client leaves meanwhile: the write is done.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.cfg.UpstreamTimeout/2)
	defer cancel()
	own := *cl // its standing may change
	obj, err := c.fetch(ctx, &own, sel, sel.query(), false)
	if err != nil {
		return err
	}
	return c.storeRead(cl.id, sel, obj, base)
}

// noteDeleted notes that cl has deleted the object of sel, which its stored lists may still have. It may also have
// only begun to, as with finalizers: then the object is read again. An error is of the answer.
func (c *Cache) noteDeleted(resp *http.Response, cl *client, sel selector) error {
	answer, rerr := answeredObject(resp)
	uid, gone := deletion(answer)
	done, err := c.noteGone(string(cl.id), sel, uid, rerr == nil && gone)
	err = errors.Join(err, c.cfg.Store.dropMissingLists(string(cl.id), sel))
	if rerr != nil {
		return rerr
	}
	if err == nil && !done {
		if err = c.readAgain(resp.Request.Context(), cl, sel, 0); missing(sel, err) {
			err = nil // noted
		}
	}
	if err != nil {
		c.cfg.Logf("cache: %s of %s, deleted: %v", sel.path(), cl.id, err)
	}
	return nil
}

// noteDeletedBefore notes that cl wanted to delete the object of sel, and there was none. An error is of the answer.
func (c *Cache) noteDeletedBefore(resp *http.Response, cl *client, sel selector) error {
	answer, err := answeredObject(resp)
	if err != nil {
		return err
	}
	st, ok := answer.(*metav1.Status)
	if !ok || !missing(sel, apierrors.FromObject(st)) {
		return nil
	}
	if d := deleteOf(resp.Request); d.since > 0 {
		err = c.cfg.Store.markMissing(string(cl.id), sel, d.since, true, c.usedNow())
	} else {
		err = c.cfg.Store.dropFound(string(cl.id), sel.key())
	}
	if err != nil {
		c.cfg.Logf("cache: %s of %s, deleted before: %v", sel.path(), cl.id, err)
	}
	return nil
}

// deletion returns what a delete's answer tells: the UID of the object, "" if it does not say, and whether the object
// is gone. Otherwise the delete has only begun.
func deletion(answer runtime.Object) (uid types.UID, gone bool) {
	if s, ok := answer.(*metav1.Status); ok {
		if s.Details != nil {
			uid = s.Details.UID
		}
		return uid, true
	}
	acc, err := meta.Accessor(answer)
	if err != nil {
		return "", true
	}
	grace := acc.GetDeletionGracePeriodSeconds() // 0 for a pod that goes at once
	return acc.GetUID(), acc.GetDeletionTimestamp() == nil || (grace != nil && *grace == 0 && len(acc.GetFinalizers()) == 0)
}

// noteGone drops id's get of the object of sel with uid, after a delete, and if it is gone, marks that for the copies in
// other sets. It is not done if copies are left that may be of another object, as with no uid.
func (c *Cache) noteGone(id string, sel selector, uid types.UID, gone bool) (done bool, err error) {
	if !gone { // and so it exists
		if err := c.cfg.Store.dropMark(id, sel); err != nil {
			return false, err
		}
	}
	own, err := c.cfg.Store.object(id, sel.key(), objectKey(sel.Namespace, sel.Name))
	if err != nil {
		return false, err
	}
	if own != nil {
		if uid != "" && uidOf(own) != uid {
			return false, nil
		}
		if err := c.cfg.Store.dropFound(id, sel.key()); err != nil {
			return false, err
		}
	}
	rv, data, err := c.cfg.Store.storedCopy(id, sel)
	if err != nil || data == nil {
		return err == nil, err
	}
	if !gone || uid == "" || uidOf(data) != uid {
		return false, nil
	}
	return true, c.cfg.Store.markMissing(id, sel, rv, true, c.usedNow())
}

// uidOf is the UID of a stored object.
func uidOf(data []byte) types.UID {
	if obj, err := decode(data); err == nil {
		if acc, err := meta.Accessor(obj); err == nil {
			return acc.GetUID()
		}
	}
	return ""
}

// noteDeletedAll drops cl's stored gets of what a delete of the collection sel has deleted. That the API is not served
// is wrong then too. An error is of the answer.
func (c *Cache) noteDeletedAll(resp *http.Response, cl *client, sel selector) error {
	answer, err := answeredObject(resp)
	if err != nil {
		return err
	}
	told := map[string]bool{} // some apiservers only say that it is done
	if items, _, err := listItems(answer); err == nil {
		for _, it := range items {
			if acc, err := meta.Accessor(it); err == nil {
				told[objectKey(cmp.Or(acc.GetNamespace(), sel.Namespace), acc.GetName())] = true
			}
		}
	}
	of := request{namespace: sel.Namespace, labels: labels.Everything(), fields: fields.Everything()}
	opts, err := listOptions(resp.Request.URL.Query())
	if err == nil && opts.LabelSelector != nil {
		of.labels = opts.LabelSelector
	}
	if err == nil && opts.FieldSelector != nil && !slices.ContainsFunc(opts.FieldSelector.Requirements(),
		func(f fields.Requirement) bool { return !selectable(sel.gvr(), f.Field) }) {
		of.fields = opts.FieldSelector
	}
	err = c.cfg.Store.dropOf(string(cl.id), func(b *bolt.Bucket, m selMeta) bool {
		if m.Missing || !m.Selector.Get {
			return m.Missing && !m.Selector.Get
		}
		key, data := b.Bucket(bucketObjects).Cursor().First()
		obj, err := decode(data)
		return told[string(key)] || err != nil || matches(obj, &of)
	}, sel.getPrefix(), sel.listPrefix())
	if err != nil {
		c.cfg.Logf("cache: %s of %s, deleted: %v", sel.path(), cl.id, err)
	}
	return nil
}

// noteExists keeps the object that cl has written if what is stored says that there is none, as cl may ask for it when it
// starts again, maybe offline. Of an answer without the whole object only the marks go. An error is of the answer.
func (c *Cache) noteExists(resp *http.Response, cl *client, sel selector) error {
	id := string(cl.id)
	failed := func(err error) {
		if err != nil {
			c.cfg.Logf("cache: %s of %s, written: %v", sel.path(), id, err)
		}
	}
	marked, err := c.cfg.Store.hasMissing(id, sel)
	own, lists, lerr := c.cfg.Store.about(id, sel)
	if err = errors.Join(err, lerr); err != nil || !(marked || own.Deleting || c.sayNone(cl.id, sel, own, lists)) { // as for most writes
		failed(err)
		return nil
	}
	obj, rerr := answeredObject(resp)
	if acc, err := meta.Accessor(obj); rerr == nil && err == nil && acc.GetName() != "" {
		named := sel.Name != ""
		sel.Name = acc.GetName()
		if uid, gone := deletion(obj); gone && acc.GetDeletionTimestamp() != nil { // it was the last finalizer
			_, err := c.noteGone(id, sel, uid, true)
			failed(err)
			return nil
		}
		if c.outdatedGet(cl.id, sel, obj) {
			return nil
		}
		if !named {
			own, lists, err = c.cfg.Store.about(id, sel)
			failed(err)
		}
		asked := own.stored() && !own.Written || own.Missing && !own.Deleted
		if _, partial := obj.(*metav1.PartialObjectMetadata); !partial && (own.Missing || c.sayNone(cl.id, sel, own, lists)) {
			_ = c.storeGet(cl.id, sel, obj, 0, !asked) // the answer is good without
		}
	}
	failed(c.cfg.Store.dropMissing(id, sel))
	return rerr
}

// sayNone reports whether the newest of own and lists that can tell says that there is no object of the get sel, or if
// that has no name, whether one may. A list that is watched does not count: it is soon to have the object.
func (c *Cache) sayNone(id Identity, sel selector, own selMeta, lists []listed) bool {
	req := byName(sel)
	none, rv := false, own.RV
	for _, l := range lists {
		covering := covers(l.selMeta, req)
		if covering && !l.has {
			if _, live, err := c.state(id, l.Selector); err == nil && live {
				return false
			}
		}
		if covering = covering || (sel.Name == "" && l.Selector.Labels == ""); l.RV > rv && (l.has || covering) {
			none, rv = !l.has, l.RV
		}
	}
	return none
}

// readAnswer returns the body of resp, and leaves it to be read again.
func readAnswer(resp *http.Response) ([]byte, error) {
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(data))
	return data, err
}

// answeredObject returns the object in resp, nil if there is none, and leaves resp to be read again.
func answeredObject(resp *http.Response) (runtime.Object, error) {
	data, err := readAnswer(resp)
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
	if u.missing && u.deleted {
		rv, _, err := c.cfg.Store.storedCopy(string(u.id), u.sel)
		return err != nil || rv > 0 // as long as there is a copy that it hides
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
