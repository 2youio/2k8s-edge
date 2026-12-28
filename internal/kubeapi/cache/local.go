package cache

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/2youio/2k8s-edge/internal/atomicfile"
	"github.com/2youio/2k8s-edge/internal/kubeapi/offlinewrites"
)

var (
	bucketKept     = []byte("kept")
	bucketRules    = []byte("rules")
	bucketWriters  = []byte("writers")
	bucketSetAside = []byte("set-aside")
)

// localRV is the least resourceVersion given offline: etcd's revisions are signed.
const localRV = uint64(1) << 63

// kept is an object of Config.OfflineWrites.LocalWrites in the newest version that the node has seen
// or made. It is not changed once it is in localWrites.kept.
type kept struct {
	Resource  schema.GroupResource `json:"resource"`
	Version   string               `json:"version"`
	Namespace string               `json:"namespace,omitempty"`
	Name      string               `json:"name"`
	// Object is nil once the object was deleted here. It is not changed.
	Object *unstructured.Unstructured `json:"object,omitempty"`
	// CoreUID and CoreRV are of the core's object that this one was, or is to replace; empty if there is none.
	CoreUID types.UID `json:"coreUID,omitempty"`
	CoreRV  string    `json:"coreRV,omitempty"`
	// Creator and Writer are the clients that created and last wrote it.
	Creator Identity `json:"creator,omitempty"`
	Writer  Identity `json:"writer,omitempty"`
	// Dirty is of an object with a write that the core does not have.
	Dirty bool `json:"dirty,omitempty"`
	// Sent is the UID given here to an object whose create was sent, maybe without an answer.
	Sent types.UID `json:"sent,omitempty"`
	// Seq tells the writes made here apart, and grows.
	Seq uint64 `json:"seq,omitempty"`

	// unverified is of an object that the core may have changed while the node was offline or off.
	unverified bool
	// unknown is of an object whose newest version was not understood or could not be stored.
	unknown bool
}

// local reports whether the node's version counts, not the core's.
func (k *kept) local() bool { return k.Dirty || k.unverified }

// created reports whether the object was created here, and the core does not know it yet.
func (k *kept) created() bool { return k.Object != nil && k.Object.GetUID() != k.CoreUID }

func (k *kept) selector() selector {
	return selector{Get: true, Group: k.Resource.Group, Version: k.Version, Resource: k.Resource.Resource, Namespace: k.Namespace, Name: k.Name}
}

func (k *kept) key() keptKey { return keptKey{k.Resource, k.Namespace, k.Name} }

func (k *kept) String() string {
	return k.Resource.String() + " " + strings.TrimPrefix(objectKey(k.Namespace, k.Name), "/")
}

// in is a copy of the object, for a client that asks for a version of the API.
func (k *kept) in(c *Cache, version string) (runtime.Object, error) {
	if k.Version != version {
		return nil, c.unavailable() // the node cannot convert it
	}
	return k.Object.DeepCopy(), nil
}

// keptKey names an object, in whatever version of the API.
type keptKey struct {
	schema.GroupResource
	namespace, name string
}

func (k keptKey) String() string {
	return strings.Join([]string{k.GroupResource.String(), k.namespace, k.name}, "\x1f")
}

func (s selector) keptKey() keptKey { return keptKey{s.gvr().GroupResource(), s.Namespace, s.Name} }

// flight is an online request for kept objects.
type flight struct {
	rule offlinewrites.LocalWrite
	sel  selector
	by   Identity // who writes, if its writes can be kept
	// changed has the keys that changed while it ran: true if offline or by a delivery.
	changed map[keptKey]bool
	// written has those that were true once, also if they were set aside since.
	written map[keptKey]bool
}

func (f *flight) hasChanged(key keptKey) bool {
	_, ok := f.changed[key]
	return ok
}

type flightKey struct{}

const (
	// stateLastID has the number of what was set aside last, also once that is cleared.
	stateLastID     = "last-set-aside"
	stateCacheEpoch = "cache-epoch"
)

// SetAside is what could not be delivered.
type SetAside struct {
	ID        uint64 `json:"id"`
	Resource  string `json:"resource,omitempty"` // empty for the loss of the whole file
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
	Why       string `json:"why"`
	IfLost    string `json:"ifLost,omitempty"`
}

// All reports whether a is of the loss of the whole file.
func (a SetAside) All() bool { return a.Resource == "" }

// Undelivered is an object that waits for its delivery though the tunnel is up.
type Undelivered struct {
	Resource, Namespace, Name, Why string
	// Since is when the first attempt failed.
	Since time.Time
}

// localWrites keeps the objects of Config.OfflineWrites.LocalWrites. A nil one keeps none.
type localWrites struct {
	c     *Cache
	store *Store

	rules map[schema.GroupResource]offlinewrites.LocalWrite // which do not change

	mu      sync.Mutex // see lock
	kept    map[keptKey]*kept
	aside   map[uint64]SetAside
	writers map[string]bool // see writerKey: whose write the apiserver has accepted
	flights map[*flight]bool
	failed  map[keptKey]failure               // deliveries
	asking  map[schema.GroupResource]Identity // the last client whose write was refused as it is not in writers
	outage  bool                              // the node is offline, and all are unverified since that began
	marked  bool                              // the file of undeliveredFile is there
	node    string                            // the node's name
	lastRV  uint64
	lastID  uint64
}

func writerKey(gr schema.GroupResource, id Identity) string { return gr.String() + "\x1f" + string(id) }

// undeliveredFile says that the file at path has something that the core does not: if it is lost, that matters.
func undeliveredFile(path string) string { return path + ".undelivered" }

func exists(path string) (bool, error) {
	_, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// openLocalWrites opens Config.LocalWritesFile. It returns nil if there is nothing to keep or deliver.
func (c *Cache) openLocalWrites() (*localWrites, error) {
	path := c.cfg.LocalWritesFile
	if path == "" {
		return nil, nil
	}
	there, err := exists(path)
	undelivered, uerr := exists(undeliveredFile(path))
	if err := errors.Join(err, uerr); err != nil {
		return nil, err
	}
	if len(c.cfg.OfflineWrites.LocalWrites) == 0 && !there && !undelivered {
		return nil, nil
	}
	buckets := [][]byte{bucketOpen, bucketState, bucketKept, bucketRules, bucketWriters, bucketSetAside}
	store, err := openFile(path, buckets, nil, c.cfg.Logf)
	if err != nil {
		return nil, err
	}
	l := &localWrites{c: c, store: store, marked: undelivered,
		flights: map[*flight]bool{}, failed: map[keptKey]failure{}, asking: map[schema.GroupResource]Identity{}, outage: true}
	if err = l.load(); err != nil {
		return nil, errors.Join(err, l.store.Close())
	}
	if len(c.cfg.OfflineWrites.LocalWrites) == 0 && len(l.kept) == 0 && len(l.aside) == 0 {
		return nil, errors.Join(l.store.Close(), os.Remove(path))
	}
	return l, nil
}

// load reads the file.
func (l *localWrites) load() error {
	var known string // the epoch of the cache file when this file was last in use, "" in a new one
	err := l.store.record(bucketState, stateCacheEpoch, &known)
	if err != nil {
		return err
	}
	epoch, follows, err := l.c.cfg.Store.follows(known)
	if err != nil {
		return err
	}
	// Writes may have gone by unseen, by a version that knows nothing of this file.
	bypassed := known != "" && !follows
	if l.aside, err = l.readSetAside(); err != nil {
		return err
	}
	if err := l.store.record(bucketState, stateLastID, &l.lastID); err != nil {
		return err
	}
	if l.writers, err = records[string, bool](l.store, bucketWriters); err != nil {
		return err
	}
	if l.marked && known == "" {
		if err := l.setAside(nil, SetAside{Why: "the file of the writes kept offline was damaged or lost"}); err != nil {
			return err
		}
		if err := atomicfile.SyncDir(filepath.Dir(l.c.cfg.LocalWritesFile)); err != nil {
			return err
		}
	}
	all, err := records[string, *kept](l.store, bucketKept)
	if err != nil {
		return err
	}
	undelivered := map[schema.GroupResource]bool{}
	l.kept = make(map[keptKey]*kept, len(all))
	for _, k := range all {
		l.kept[k.key()] = k
		l.lastRV = max(l.lastRV, k.Seq)
		undelivered[k.Resource] = undelivered[k.Resource] || k.Dirty
	}
	if err := l.loadRules(undelivered); err != nil {
		return err
	}
	var gone []string
	for _, k := range all {
		rule, configured := l.rules[k.Resource]
		switch {
		case bypassed && k.Dirty:
			err = l.setAside(k, SetAside{Why: "a version of 2k8s-kube-api that does not know it ran in between, or the cache file was lost", IfLost: rule.IfLost})
		case bypassed, !configured:
			gone = append(gone, k.key().String())
			delete(l.kept, k.key())
		}
		if err != nil {
			return err
		}
	}
	if err := dropRecords(l.store, bucketKept, slices.Values(gone)); err != nil {
		return err
	}
	l.unverify()
	return errors.Join(l.unmark(), l.store.putRecord(bucketState, stateCacheEpoch, epoch)) // last: until then a start does the same again
}

func (l *localWrites) readSetAside() (map[uint64]SetAside, error) {
	recs, err := records[string, SetAside](l.store, bucketSetAside)
	out := map[uint64]SetAside{}
	for _, a := range recs {
		out[a.ID] = a
		l.lastID = max(l.lastID, a.ID)
	}
	return out, err
}

// loadRules takes the configured rules, and the former ones of resources with something undelivered,
// under which no more is written.
func (l *localWrites) loadRules(undelivered map[schema.GroupResource]bool) error {
	l.rules = map[schema.GroupResource]offlinewrites.LocalWrite{}
	former, err := records[string, offlinewrites.LocalWrite](l.store, bucketRules)
	if err != nil {
		return err
	}
	for _, r := range former {
		if undelivered[r.GroupResource()] {
			r.Verbs = nil
			l.rules[r.GroupResource()] = r
		}
	}
	for _, r := range l.c.cfg.OfflineWrites.LocalWrites {
		l.rules[r.GroupResource()] = r
	}
	return l.store.update(func(tx *bolt.Tx) error {
		if err := tx.DeleteBucket(bucketRules); err != nil {
			return err
		}
		b, err := tx.CreateBucket(bucketRules)
		for gr, r := range l.rules {
			if err == nil {
				err = putJSON(b, gr.String(), r)
			}
		}
		return err
	})
}

func (l *localWrites) close() error {
	if l == nil {
		return nil
	}
	return l.store.Close()
}

// run notices outages and delivers until ctx ends.
func (l *localWrites) run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Go(func() {
		wait.UntilWithContext(ctx, func(context.Context) {
			l.lock()
			l.mu.Unlock()
		}, l.c.cfg.DeliverEvery)
	})
	wg.Go(func() { wait.UntilWithContext(ctx, l.deliverAll, l.c.cfg.DeliverEvery) })
	wg.Wait()
}

// lock locks l.mu, and notices an outage: all objects are unverified then, as the core may change them now.
func (l *localWrites) lock() {
	l.mu.Lock()
	off := l.c.offline()
	if off && !l.outage {
		l.unverify()
	}
	l.outage = off
}

func (l *localWrites) unverify() {
	for key, k := range l.kept {
		if l.deliverable(k) {
			n := *k
			n.unverified = true
			l.kept[key] = &n
		}
	}
	clear(l.failed)
}

// deliverable reports whether somebody could deliver k.
func (l *localWrites) deliverable(k *kept) bool { return !k.unknown && len(l.mayWrite(k)) > 0 }

// mayWrite are the clients that the apiserver lets write k, as far as is known: first the one that did last.
func (l *localWrites) mayWrite(k *kept) []Identity {
	var ids []Identity
	if k.Writer != "" {
		ids = append(ids, k.Writer)
	}
	for _, key := range slices.Sorted(maps.Keys(l.writers)) {
		if id, ok := strings.CutPrefix(key, writerKey(k.Resource, "")); ok {
			ids = append(ids, Identity(id))
		}
	}
	return ids
}

// owns is owned without l.mu.
func (l *localWrites) owns(rule offlinewrites.LocalWrite, obj *unstructured.Unstructured) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.owned(rule, obj)
}

// owned reports whether obj is the node's own by the rule. l.mu is held.
func (l *localWrites) owned(rule offlinewrites.LocalWrite, obj *unstructured.Unstructured) bool {
	if l.node == "" { // else known, and it stays
		l.node = l.c.nodeName()
	}
	return rule.Owned.By(l.node, obj.Object)
}

// put stores k, which is new. written is of a change made here, not on the core. l.mu is held.
func (l *localWrites) put(k *kept, written bool) error {
	if l.outage && l.deliverable(k) {
		k.unverified = true // an answer from before the outage: the core may change it since
	}
	if k.Dirty {
		if err := l.mark(); err != nil {
			return err
		}
	}
	if err := l.store.putRecord(bucketKept, k.key().String(), k); err != nil {
		return err
	}
	l.set(k.key(), k, written)
	return l.unmark()
}

// drop forgets k, as put stores it.
func (l *localWrites) drop(k *kept, written bool) error {
	if err := l.forget(k.key()); err != nil {
		return err
	}
	l.set(k.key(), nil, written)
	return l.unmark()
}

// forget drops a key on disk only.
func (l *localWrites) forget(key keptKey) error {
	return dropRecords(l.store, bucketKept, slices.Values([]string{key.String()}))
}

// set changes l.kept, not the disk.
func (l *localWrites) set(key keptKey, next *kept, written bool) {
	if l.kept[key] = next; next == nil {
		delete(l.kept, key)
	}
	for f := range l.flights {
		if f.rule.GroupResource() == key.GroupResource {
			f.changed[key] = written || next != nil && f.changed[key]
			f.written[key] = written || f.written[key]
		}
	}
}

// mark makes undeliveredFile.
func (l *localWrites) mark() error {
	if l.marked {
		return nil
	}
	if err := atomicfile.Write(undeliveredFile(l.c.cfg.LocalWritesFile), nil, fileMode); err != nil {
		return err
	}
	l.marked = true
	return nil
}

// unmark removes undeliveredFile once nothing is undelivered.
func (l *localWrites) unmark() error {
	if !l.marked {
		return nil
	}
	for _, k := range l.kept {
		if k.Dirty {
			return nil
		}
	}
	if err := os.Remove(undeliveredFile(l.c.cfg.LocalWritesFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	l.marked = false
	return nil
}

// setAside gives k up, if it is not nil, and keeps a for the administrator.
func (l *localWrites) setAside(k *kept, a SetAside) error {
	l.lastID = max(l.lastID+1, uint64(max(l.c.now().Unix(), 0))) // one from before a loss of the file may have been cleared
	a.ID = l.lastID
	if k != nil {
		a.Resource, a.Namespace, a.Name = k.Resource.String(), k.Namespace, k.Name
	}
	err := l.store.update(func(tx *bolt.Tx) error {
		if k != nil {
			if err := tx.Bucket(bucketKept).Delete([]byte(k.key().String())); err != nil {
				return err
			}
		}
		if err := putJSON(tx.Bucket(bucketState), stateLastID, a.ID); err != nil {
			return err
		}
		return putJSON(tx.Bucket(bucketSetAside), strconv.FormatUint(a.ID, 10), a)
	})
	if err != nil {
		return err
	}
	l.aside[a.ID] = a
	if k == nil {
		l.c.cfg.Logf("cache: local writes: %s", a.Why)
		return nil
	}
	l.c.cfg.Logf("cache: local writes: %s is not delivered: %s; it was %s", k, a.Why, k.content())
	l.set(k.key(), nil, false) // the core's counts
	return l.unmark()
}

func (k *kept) content() string {
	if k.Object == nil {
		return "deleted"
	}
	data, _ := k.Object.MarshalJSON()
	return string(bytes.TrimSpace(data))
}

// flight is one that is not noted yet, nil if nothing is kept of the resource.
func (l *localWrites) flight(sel selector) *flight {
	if l == nil {
		return nil
	}
	rule, ok := l.rules[sel.gvr().GroupResource()]
	if !ok {
		return nil
	}
	return &flight{rule: rule, sel: sel, changed: map[keptKey]bool{}, written: map[keptKey]bool{}}
}

// begin notes an online request. It is nil if nothing is kept of the resource.
func (l *localWrites) begin(sel selector) *flight {
	f := l.flight(sel)
	if f != nil {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.flights[f] = true
	}
	return f
}

func (l *localWrites) end(f *flight) {
	if f == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.flights, f)
}

// whence is where a version of an object was seen.
type whence int

const (
	seenMaybeOld whence = iota // in a watch, or an answer from the apiserver's cache
	seenPresent                // when the request was made
	seenWritten                // as the answer to a write
	seenCreated
)

// read notes what an online read answered: the present state, or maybe an older one.
func (l *localWrites) read(f *flight, answer runtime.Object, err error, present bool) {
	if f == nil {
		return
	}
	from := seenMaybeOld
	if present {
		from = seenPresent
	}
	items, all := []runtime.Object{answer}, false
	switch {
	case err != nil:
		if !present || !missing(f.sel, err) {
			return
		}
		items = nil
	case !f.sel.Get:
		if items, _, err = listItems(answer); err != nil {
			return
		}
		lm, lerr := meta.ListAccessor(answer)
		all = present && lerr == nil && lm.GetContinue() == "" && f.sel.Labels == "" && f.sel.Fields == ""
	}
	l.lock()
	defer l.mu.Unlock()
	if err != nil {
		err = l.gone(f, f.sel.keptKey())
	}
	there := map[keptKey]bool{}
	for _, it := range items {
		err = errors.Join(err, l.see(f, it, from))
		if acc, aerr := meta.Accessor(it); all && aerr == nil {
			there[keptKey{f.rule.GroupResource(), acc.GetNamespace(), acc.GetName()}] = true
		}
	}
	for key := range l.kept {
		if all && !there[key] && key.GroupResource == f.rule.GroupResource() && (f.sel.Namespace == "" || f.sel.Namespace == key.namespace) {
			err = errors.Join(err, l.gone(f, key))
		}
	}
	if err != nil {
		l.c.cfg.Logf("cache: local writes: reading %s: %v", f.sel.path(), err)
	}
}

// event notes a watch's event.
func (l *localWrites) event(sel selector, obj runtime.Object, deleted bool) {
	f := l.flight(sel)
	u, ok := obj.(*unstructured.Unstructured)
	if f == nil || !ok {
		return
	}
	key := keptKey{f.rule.GroupResource(), u.GetNamespace(), u.GetName()}
	l.lock()
	defer l.mu.Unlock()
	var err error
	switch have := l.kept[key]; {
	case have == nil:
	case !deleted:
		err = l.see(f, u, seenMaybeOld)
	case sel.Labels == "" && sel.Fields == "" && have.CoreUID == u.GetUID(): // else it may only match no more
		err = l.gone(f, key)
	}
	if err != nil {
		l.c.cfg.Logf("cache: local writes: an event of %s: %v", sel.path(), err)
	}
}

// gone drops an object that the core does not have. l.mu is held.
func (l *localWrites) gone(f *flight, key keptKey) error {
	have := l.kept[key]
	if have == nil || have.local() || f.hasChanged(key) {
		return nil
	}
	err := l.drop(have, false)
	if err != nil {
		l.unknown(f, key)
	}
	return err
}

// see keeps obj if it is the node's own and the newest version. l.mu is held.
func (l *localWrites) see(f *flight, obj runtime.Object, from whence) error {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil
	}
	key := keptKey{f.rule.GroupResource(), u.GetNamespace(), u.GetName()}
	err := l.saw(f, key, u, from)
	if err != nil {
		l.unknown(f, key)
	}
	return err
}

func (l *localWrites) saw(f *flight, key keptKey, u *unstructured.Unstructured, from whence) error {
	rv, err := objectRV(u)
	if err != nil {
		return err
	}
	have := l.kept[key]
	wrote := from == seenWritten || from == seenCreated
	next := kept{Resource: key.GroupResource, Namespace: key.namespace, Name: key.name}
	if have != nil {
		next = *have
	}
	switch {
	case have != nil && have.local():
		return nil
	case have != nil && !have.unknown:
		haveRV, _ := parseRV(have.CoreRV)
		older := rv < haveRV && (from != seenPresent || f.hasChanged(key)) // else the apiserver's store went back
		if older || (rv == haveRV && !wrote) {
			return nil
		}
		if f.rule.Owned.CreatedHere && have.CoreUID != u.GetUID() && from != seenCreated {
			return l.drop(have, false) // another one, made elsewhere
		}
	case from == seenMaybeOld, (from == seenPresent || have != nil) && f.hasChanged(key):
		return nil // a newer one may be known to somebody
	case have == nil && f.hasChanged(key): // maybe deleted since it was written
		l.unknown(f, key)
		return nil
	case f.rule.Owned.CreatedHere && from != seenCreated && have == nil:
		return nil
	}
	if !l.owned(f.rule, u) {
		if have == nil {
			return nil
		}
		return l.drop(have, false)
	}
	if wrote && f.by != "" {
		next.Writer = f.by
	}
	if from == seenCreated {
		next.Creator = f.by
	}
	next.take(u)
	return l.put(&next, false)
}

// take makes k the core's object u.
func (k *kept) take(u *unstructured.Unstructured) {
	k.hold(u)
	k.CoreUID, k.CoreRV = u.GetUID(), u.GetResourceVersion()
	k.Dirty, k.unverified, k.unknown, k.Sent = false, false, false, ""
}

// hold makes u the object of k.
func (k *kept) hold(u *unstructured.Unstructured) {
	k.Object = &unstructured.Unstructured{Object: u.Object} // u may be in the memory of a long list
	k.Version = u.GroupVersionKind().Version
}

// answered notes the answer to an online write of f. Its error is for the client, which must not think that
// what it wrote is known here.
func (l *localWrites) answered(resp *http.Response, f *flight) error {
	forbidden := resp.StatusCode == http.StatusForbidden
	if !forbidden && resp.StatusCode/100 != 2 || resp.Request.URL.Query().Has("dryRun") {
		return nil
	}
	var obj runtime.Object
	var u *unstructured.Unstructured
	var err error
	if !forbidden {
		obj, err = answeredObject(resp)
		u, _ = obj.(*unstructured.Unstructured)
	}
	key := f.sel.keptKey()
	if u != nil && (u.GroupVersionKind().Group != key.Group || u.GetName() == "" || u.GetUID() == "") {
		u = nil
	}
	if u != nil {
		key.name = cmp.Or(key.name, u.GetName())
	}
	l.lock()
	defer l.mu.Unlock()
	if f.by != "" {
		if err := l.noteWriter(key.GroupResource, f.by, !forbidden); err != nil {
			return err
		}
	}
	if forbidden {
		return nil
	}
	if err != nil {
		l.unknown(f, key)
		return err
	}
	if have := l.kept[key]; f.written[key] || have != nil && have.local() { // the node's version counts since
		return apierrors.NewConflict(key.GroupResource, key.name, errors.New("it was written meanwhile, while the apiserver was out of reach"))
	}
	deleted := resp.Request.Method == http.MethodDelete
	switch {
	case deleted && key.name == "":
		for other, k := range l.kept {
			if other.GroupResource == key.GroupResource && (key.namespace == "" || other.namespace == key.namespace) && !k.local() {
				err = errors.Join(err, l.drop(k, false))
			}
		}
	case deleted && (u == nil || u.GetDeletionTimestamp() == nil):
		err = l.deleted(f, key, deletedUID(obj))
	case u == nil:
		l.unknown(f, key)
	case resp.StatusCode == http.StatusCreated:
		err = l.see(f, u, seenCreated)
	default:
		err = l.see(f, u, seenWritten)
	}
	if err != nil {
		l.unknown(f, key)
	}
	return err
}

// deletedUID is that of the object of which obj says that it is deleted, "" if it does not say.
func deletedUID(obj runtime.Object) types.UID {
	switch o := obj.(type) {
	case *metav1.Status:
		if o.Details != nil {
			return o.Details.UID
		}
	case *unstructured.Unstructured:
		return o.GetUID()
	}
	return ""
}

// deleted drops the object that a client has deleted online, also if it changed while the request ran. l.mu is held.
func (l *localWrites) deleted(f *flight, key keptKey, uid types.UID) error {
	have := l.kept[key]
	switch {
	case have == nil:
		return nil
	case uid != "" && uid == have.CoreUID:
		return l.drop(have, false)
	case uid == "" && f.hasChanged(key):
		l.unknown(f, key)
		return nil
	}
	return l.gone(f, key)
}

// unknown notes that the node does not have the newest version of an object, if it has one at all.
func (l *localWrites) unknown(f *flight, key keptKey) {
	n := kept{Resource: key.GroupResource, Namespace: key.namespace, Name: key.name, Version: f.sel.Version}
	have := l.kept[key]
	if have != nil {
		n = *have
	}
	if key.name == "" || n.local() || n.unknown {
		return
	}
	n.unknown = true
	l.set(key, &n, false)
	if have == nil {
		return
	}
	// After a restart too: better no version than an old one.
	if err := l.forget(key); err != nil {
		l.c.cfg.Logf("cache: local writes: %s: %v", &n, err)
	}
}

// noteWriter records whether the apiserver accepts id's writes of a resource. l.mu is held.
func (l *localWrites) noteWriter(gr schema.GroupResource, id Identity, may bool) error {
	key := writerKey(gr, id)
	if l.writers[key] == may {
		return nil
	}
	var err error
	if may {
		err = l.store.putRecord(bucketWriters, key, true)
	} else {
		err = dropRecords(l.store, bucketWriters, slices.Values([]string{key}))
	}
	if err != nil {
		return err
	}
	if l.writers[key] = may; !may {
		delete(l.writers, key)
	}
	return nil
}

// newer reports whether k is to be shown instead of an answer of the apiserver, nil if that has no such object:
// if it counts, or was delivered while the answer was on its way.
func (k *kept) newer(answer runtime.Object) bool {
	switch {
	case k.unknown:
		return false
	case k.local(), answer == nil:
		return true
	}
	rv, err := objectRV(answer)
	have, _ := parseRV(k.CoreRV)
	return err == nil && rv < have
}

// waits reports whether the core is to get the node's version of an object, with the tunnel up.
func (l *localWrites) waits(sel selector) bool {
	l.lock()
	defer l.mu.Unlock()
	k := l.kept[sel.keptKey()]
	return !l.outage && k != nil && k.local()
}

// get is what an online read of an object is answered with: the node's version if that is newer.
func (l *localWrites) get(req *request, answer runtime.Object, err error) (runtime.Object, error) {
	if req.flight == nil {
		return answer, err
	}
	sel := req.flight.sel
	if !sel.Get || (err != nil && !missing(sel, err)) {
		return answer, err
	}
	key := sel.keptKey()
	l.lock()
	k, dropped := l.kept[key], req.flight.changed[key]
	l.mu.Unlock()
	switch {
	case k == nil && dropped, k != nil && !k.unknown && k.Object == nil: // deleted here, maybe since the answer was given
		return nil, apierrors.NewNotFound(key.GroupResource, sel.Name)
	case k == nil || !k.newer(answer):
		return answer, err
	case err != nil && k.Creator != req.id && k.Writer != req.id:
		return nil, err
	}
	return k.in(l.c, sel.Version)
}

// storedOrKept answers a get from what is kept, for a client that made it or would be shown what is stored, else
// from the store.
func (c *Cache) storedOrKept(id Identity, sel selector) (runtime.Object, error) {
	l := c.local
	f := l.flight(sel)
	if f == nil {
		return c.storedObject(id, sel)
	}
	l.lock()
	k, off := l.kept[sel.keptKey()], l.outage
	l.mu.Unlock()
	known := k != nil && !k.unknown
	switch {
	case known && k.Object == nil:
		return nil, apierrors.NewNotFound(sel.gvr().GroupResource(), sel.Name)
	case known && (k.Creator == id || k.Writer == id):
		return k.in(c, sel.Version)
	}
	obj, err := c.storedObject(id, sel)
	switch {
	case known && err == nil:
		return k.in(c, sel.Version)
	case k == nil && off && f.rule.Owned.CreatedHere && apierrors.IsServiceUnavailable(err):
		return nil, apierrors.NewNotFound(sel.gvr().GroupResource(), sel.Name)
	}
	return obj, err
}

// list puts the node's versions into the items of a list. stored is of the cache's, all of the last page, which gets those of the
// client's objects that are not in it.
func (l *localWrites) list(req *request, items []runtime.Object, stored, all bool) ([]runtime.Object, error) {
	gr := req.gvr.GroupResource()
	if l == nil {
		return items, nil
	}
	if _, ok := l.rules[gr]; !ok {
		return items, nil
	}
	l.lock()
	off := l.outage
	have := map[keptKey]*kept{} // nil if deleted here since
	var changed map[keptKey]bool
	if req.flight != nil {
		changed = maps.Clone(req.flight.changed)
		for key, written := range changed {
			if written && l.kept[key] == nil {
				have[key] = nil
			}
		}
	}
	for key, k := range l.kept {
		if key.GroupResource == gr && !k.unknown {
			have[key] = k
		}
	}
	l.mu.Unlock()
	if len(have) == 0 {
		return items, nil
	}
	var out []runtime.Object
	add := func(k *kept) error {
		if k.Object == nil || !matches(k.Object, req) {
			return nil
		}
		obj, err := k.in(l.c, req.gvr.Version)
		out = append(out, obj)
		return err
	}
	for _, it := range items {
		u, ok := it.(*unstructured.Unstructured)
		if !ok {
			out = append(out, it)
			continue
		}
		key := keptKey{gr, u.GetNamespace(), u.GetName()}
		k, known := have[key]
		delete(have, key)
		switch {
		case !known, k != nil && !stored && !off && !k.newer(it):
			out = append(out, it)
		case k != nil:
			if err := add(k); err != nil {
				return nil, err
			}
		}
	}
	if !all {
		return out, nil
	}
	for _, key := range slices.SortedFunc(maps.Keys(have), func(a, b keptKey) int { return cmp.Compare(a.String(), b.String()) }) {
		if k := have[key]; k != nil && (stored || off || k.local() || changed[key]) && (k.Creator == req.id || k.Writer == req.id) {
			if err := add(k); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// LocalWrites returns what was set aside, by its number, and what waits for its delivery since before the given time.
func (c *Cache) LocalWrites(before time.Time) (aside []SetAside, waiting []Undelivered) {
	l := c.local
	if l == nil {
		return nil, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, id := range slices.Sorted(maps.Keys(l.aside)) {
		aside = append(aside, l.aside[id])
	}
	for key, f := range l.failed {
		if k := l.kept[key]; k != nil && k.local() && f.since.Before(before) {
			waiting = append(waiting, Undelivered{k.Resource.String(), k.Namespace, k.Name, f.why, f.since})
		}
	}
	slices.SortFunc(waiting, func(a, b Undelivered) int { return cmp.Or(a.Since.Compare(b.Since), cmp.Compare(a.Name, b.Name)) })
	return aside, waiting
}

// CountLocalWrites counts by resource what the core does not have yet, and what was set aside. It returns
// nil if the node keeps nothing.
func (c *Cache) CountLocalWrites() (undelivered, aside map[string]int) {
	l := c.local
	if l == nil {
		return nil, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	undelivered, aside = map[string]int{}, map[string]int{}
	for gr := range l.rules {
		undelivered[gr.String()], aside[gr.String()] = 0, 0
	}
	for _, k := range l.kept {
		if k.Dirty {
			undelivered[k.Resource.String()]++
		}
	}
	for _, a := range l.aside {
		aside[a.Resource]++
	}
	return undelivered, aside
}

// ClearLocalWrites forgets what was set aside up to a number.
func (c *Cache) ClearLocalWrites(upTo uint64) error {
	l := c.local
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var keys []string
	for id := range l.aside {
		if id <= upTo {
			keys = append(keys, strconv.FormatUint(id, 10))
		}
	}
	if err := dropRecords(l.store, bucketSetAside, slices.Values(keys)); err != nil {
		return err
	}
	maps.DeleteFunc(l.aside, func(id uint64, _ SetAside) bool { return id <= upTo })
	return nil
}

// refused is the answer to a write that is not kept. l.mu is held.
func (l *localWrites) refused(why string) error {
	state := "the apiserver is unreachable"
	if !l.outage {
		state = "the apiserver has yet to get the node's version of the object"
	}
	return l.c.unavailableAs(state + ", and the node does not keep this write: " + why)
}
