package cache

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	// Object is empty once the object was deleted here.
	Object json.RawMessage `json:"object,omitempty"`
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
	// Seq is the number of the last write made here.
	Seq uint64 `json:"seq,omitempty"`

	obj *unstructured.Unstructured // Object
	// unverified is of an object that the core may have changed while the node was offline or off.
	unverified bool
	// unknown is of an object whose newest version was not understood or could not be stored.
	unknown bool
}

// local reports whether the node's version counts, not the core's.
func (k *kept) local() bool { return k.Dirty || k.unverified }

// created reports whether the object was created here, and the core does not know it yet.
func (k *kept) created() bool { return k.obj != nil && k.obj.GetUID() != k.CoreUID }

func (k *kept) selector() selector {
	return selector{Get: true, Group: k.Resource.Group, Version: k.Version, Resource: k.Resource.Resource, Namespace: k.Namespace, Name: k.Name}
}

func (k *kept) key() string { return keptKey(k.Resource, k.Namespace, k.Name) }

func (k *kept) String() string {
	return k.Resource.String() + " " + strings.TrimPrefix(objectKey(k.Namespace, k.Name), "/")
}

// in is a copy of the object, for a client that asks for a version of the API.
func (k *kept) in(c *Cache, version string) (runtime.Object, error) {
	if k.Version != version {
		return nil, c.unavailable() // the node cannot convert it
	}
	return k.obj.DeepCopy(), nil
}

func keptKey(gr schema.GroupResource, namespace, name string) string {
	return strings.Join([]string{gr.String(), namespace, name}, "\x1f")
}

// flight is an online request for kept objects, with the keys that changed while it ran.
type flight struct {
	rule    offlinewrites.LocalWrite
	sel     selector
	changed map[string]bool // in any way
	written map[string]bool // offline, or by a delivery
}

type flightKey struct{}

// SetAside is what could not be delivered.
type SetAside struct {
	ID        uint64    `json:"id"`
	Time      time.Time `json:"time"`
	Resource  string    `json:"resource,omitempty"`
	Namespace string    `json:"namespace,omitempty"`
	Name      string    `json:"name,omitempty"`
	Why       string    `json:"why"`
	IfLost    string    `json:"ifLost,omitempty"`
	// All is of the loss of the whole file.
	All bool `json:"all,omitempty"`
}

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
	path  string

	mu      sync.Mutex
	rules   map[schema.GroupResource]offlinewrites.LocalWrite
	kept    map[string]*kept
	aside   map[uint64]SetAside
	writers map[string]bool // see writerKey: whose write the apiserver has accepted
	flights map[*flight]bool
	failed  map[string]failure                // deliveries
	asking  map[schema.GroupResource]Identity // the last client whose write was refused as it is not in writers
	outage  bool                              // all are unverified since it began
	marked  bool                              // the file of markUndelivered is there
	lastRV  uint64
	lastSeq uint64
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
	db, err := openSound(path, buckets, nil)
	if errors.Is(err, errDamaged) {
		c.cfg.Logf("cache: %s: %v; starting empty", path, err)
		if err = os.Rename(path, path+".damaged"); err == nil {
			db, err = openSound(path, buckets, nil)
		}
	}
	if err != nil {
		return nil, err
	}
	l := &localWrites{c: c, store: &Store{db: db, crash: crash(path)}, path: path, marked: undelivered,
		flights: map[*flight]bool{}, failed: map[string]failure{}, asking: map[schema.GroupResource]Identity{}, outage: true}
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
	var seen time.Time // zero in a new file
	err := l.store.record(bucketState, stateOnline, &seen)
	if err != nil {
		return err
	}
	now := l.c.cfg.Store.online.Load().Seen
	// A version that knows nothing of this file keeps the time online in the cache file only: writes went by unseen.
	bypassed := !seen.IsZero() && now.After(seen) && !l.c.cfg.Store.created
	if l.aside, err = l.readSetAside(); err != nil {
		return err
	}
	if l.writers, err = records[string, bool](l.store, bucketWriters); err != nil {
		return err
	}
	if l.marked && seen.IsZero() {
		if err := l.setAside(nil, SetAside{All: true, Why: "the file of the writes kept offline was damaged or lost"}); err != nil {
			return err
		}
		if err := atomicfile.SyncDir(filepath.Dir(l.path)); err != nil {
			return err
		}
	}
	all, err := records[string, *kept](l.store, bucketKept)
	if err != nil {
		return err
	}
	undelivered := map[schema.GroupResource]bool{}
	for _, k := range all {
		if len(k.Object) > 0 {
			obj, err := decode(k.Object)
			u, ok := obj.(*unstructured.Unstructured)
			if err != nil || !ok {
				return fmt.Errorf("%s: %s: not an object: %w", l.path, k, err)
			}
			k.obj = u
			rv, _ := parseRV(u.GetResourceVersion())
			l.lastRV = max(l.lastRV, rv)
		}
		l.lastSeq = max(l.lastSeq, k.Seq)
		undelivered[k.Resource] = undelivered[k.Resource] || k.Dirty
	}
	l.kept = all
	if err := l.loadRules(undelivered); err != nil {
		return err
	}
	for _, k := range slices.Collect(maps.Values(all)) {
		rule, configured := l.rules[k.Resource]
		switch {
		case bypassed && k.Dirty:
			err = l.setAside(k, SetAside{Why: "a version of 2k8s-kube-api that does not know it ran in between", IfLost: rule.IfLost})
		case bypassed, !configured:
			err = l.commit(k, nil, false)
		}
		if err != nil {
			return err
		}
	}
	l.unverify()
	return errors.Join(l.markUndelivered(), l.seenOnline(now))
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

func putJSON(b *bolt.Bucket, key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return b.Put([]byte(key), data)
}

// seenOnline is to be called before Store.SeenOnline.
func (l *localWrites) seenOnline(now time.Time) error {
	if l == nil {
		return nil
	}
	return l.store.putRecord(bucketState, stateOnline, now)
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
			l.mu.Lock()
			defer l.mu.Unlock()
			l.offline()
		}, l.c.cfg.DeliverEvery)
	})
	wg.Go(func() { wait.UntilWithContext(ctx, l.deliverAll, l.c.cfg.DeliverEvery) })
	wg.Wait()
}

// offline reports whether the node is offline, with l.mu held. The first time in an outage it makes all objects
// unverified: the core may change them now.
func (l *localWrites) offline() bool {
	off := l.c.offline()
	if off && !l.outage {
		l.unverify()
	}
	l.outage = off
	return off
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

// owned reports whether obj is the node's own by the rule.
func (l *localWrites) owned(rule offlinewrites.LocalWrite, obj *unstructured.Unstructured) bool {
	if rule.Owned.CreatedHere {
		return true // only such are kept
	}
	node := l.c.nodeName()
	have, ok, err := unstructured.NestedString(obj.Object, strings.Split(rule.Owned.Field, ".")...)
	return node != "" && ok && err == nil && have == rule.Owned.Of(node)
}

// commit stores next, or drops have if next is nil. written is of a change made here, not on the core.
// l.mu is held.
func (l *localWrites) commit(have, next *kept, written bool) error {
	key := cmp.Or(next, have).key()
	if next != nil && l.offline() && l.deliverable(next) {
		next.unverified = true // an answer from before the outage: the core may change it since
	}
	if next != nil && next.Dirty {
		if err := l.mark(); err != nil {
			return err
		}
	}
	err := l.store.update(func(tx *bolt.Tx) error {
		if next == nil {
			return tx.Bucket(bucketKept).Delete([]byte(key))
		}
		return putJSON(tx.Bucket(bucketKept), key, next)
	})
	if err != nil {
		return err
	}
	l.set(key, next, written)
	return l.markUndelivered()
}

// set is commit in memory only.
func (l *localWrites) set(key string, next *kept, written bool) {
	if l.kept[key] = next; next == nil {
		delete(l.kept, key)
	}
	for f := range l.flights {
		f.changed[key] = true
		if written {
			f.written[key] = true
		}
	}
}

func (l *localWrites) mark() error {
	if l.marked {
		return nil
	}
	if err := atomicfile.Write(undeliveredFile(l.path), nil, fileMode); err != nil {
		return err
	}
	l.marked = true
	return nil
}

// markUndelivered removes the file of that name once nothing is undelivered.
func (l *localWrites) markUndelivered() error {
	if !l.marked {
		return nil
	}
	for _, k := range l.kept {
		if k.Dirty {
			return nil
		}
	}
	if err := os.Remove(undeliveredFile(l.path)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	l.marked = false
	return nil
}

// setAside gives k up, if it is not nil, and keeps a for the administrator.
func (l *localWrites) setAside(k *kept, a SetAside) error {
	a.Time = l.c.now()
	l.lastID = max(l.lastID+1, uint64(max(a.Time.Unix(), 0))) // one from before a loss of the file may have been cleared
	a.ID = l.lastID
	if k != nil {
		a.Resource, a.Namespace, a.Name = k.Resource.String(), k.Namespace, k.Name
	}
	err := l.store.update(func(tx *bolt.Tx) error {
		if k != nil {
			if err := tx.Bucket(bucketKept).Delete([]byte(k.key())); err != nil {
				return err
			}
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
	l.c.cfg.Logf("cache: local writes: %s is not delivered: %s; it was %s", k, a.Why, cmp.Or(string(k.Object), "deleted"))
	l.set(k.key(), nil, true)
	return l.markUndelivered()
}

// begin notes an online request. It is nil if nothing is kept of the resource.
func (l *localWrites) begin(sel selector) *flight {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.beginLocked(sel)
}

func (l *localWrites) beginLocked(sel selector) *flight {
	rule, ok := l.rules[sel.gvr().GroupResource()]
	if !ok {
		return nil
	}
	f := &flight{rule: rule, sel: sel, changed: map[string]bool{}, written: map[string]bool{}}
	l.flights[f] = true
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
	l.mu.Lock()
	defer l.mu.Unlock()
	from := seenMaybeOld
	if present {
		from = seenPresent
	}
	switch {
	case err != nil:
		if have := l.kept[keptKey(f.rule.GroupResource(), f.sel.Namespace, f.sel.Name)]; have != nil && present && missing(f.sel, err) {
			err = l.gone(f, have)
		} else {
			err = nil
		}
	case f.sel.Get:
		err = l.see(f, answer, from, "")
	default:
		var items []runtime.Object
		if items, _, err = listItems(answer); err == nil {
			for _, it := range items {
				err = errors.Join(err, l.see(f, it, from, ""))
			}
		}
	}
	if err != nil {
		l.c.cfg.Logf("cache: local writes: reading %s: %v", f.sel.path(), err)
	}
}

// event notes a watch's event.
func (l *localWrites) event(sel selector, obj runtime.Object, deleted bool) {
	f := l.begin(sel)
	if f == nil {
		return
	}
	defer l.end(f)
	l.mu.Lock()
	defer l.mu.Unlock()
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return
	}
	var err error
	if !deleted {
		err = l.see(f, u, seenMaybeOld, "")
	} else if have := l.kept[keptKey(f.rule.GroupResource(), u.GetNamespace(), u.GetName())]; have != nil && have.CoreUID == u.GetUID() {
		err = l.gone(f, have)
	}
	if err != nil {
		l.c.cfg.Logf("cache: local writes: an event of %s: %v", sel.path(), err)
	}
}

// gone drops an object that the core does not have. l.mu is held.
func (l *localWrites) gone(f *flight, have *kept) error {
	if have.local() || f.changed[have.key()] {
		return nil
	}
	return l.commit(have, nil, false)
}

// see keeps obj if it is the node's own and the newest version. l.mu is held.
func (l *localWrites) see(f *flight, obj runtime.Object, from whence, by Identity) error {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil
	}
	rv, err := objectRV(u)
	if err != nil {
		return err
	}
	gr := f.rule.GroupResource()
	key := keptKey(gr, u.GetNamespace(), u.GetName())
	have := l.kept[key]
	wrote := from == seenWritten || from == seenCreated
	next := &kept{Resource: gr, Namespace: u.GetNamespace(), Name: u.GetName()}
	switch {
	case have != nil && have.local():
		return nil
	case have != nil && !have.unknown:
		haveRV, _ := parseRV(have.CoreRV)
		older := rv < haveRV && (from != seenPresent || f.changed[key]) // else the apiserver's store went back
		if older || (rv == haveRV && !wrote) {
			return nil
		}
		if f.rule.Owned.CreatedHere && have.CoreUID != u.GetUID() && from != seenCreated {
			return l.commit(have, nil, false) // another one, made elsewhere
		}
		*next = *have
	case from == seenMaybeOld, from == seenPresent && f.changed[key]:
		return nil // a newer one may be known to somebody
	case f.rule.Owned.CreatedHere && from != seenCreated && have == nil:
		return nil
	case have != nil:
		*next = *have
	}
	if !l.owned(f.rule, u) {
		if have == nil {
			return nil
		}
		return l.commit(have, nil, false)
	}
	if wrote {
		next.Writer = by
	}
	if from == seenCreated {
		next.Creator = by
	}
	if err := next.take(u); err != nil {
		return err
	}
	return l.commit(have, next, false)
}

// take makes k the core's object u.
func (k *kept) take(u *unstructured.Unstructured) error {
	if err := k.hold(u); err != nil {
		return err
	}
	k.CoreUID, k.CoreRV = u.GetUID(), u.GetResourceVersion()
	k.Dirty, k.unverified, k.unknown, k.Sent = false, false, false, ""
	return nil
}

// hold makes u the object of k.
func (k *kept) hold(u *unstructured.Unstructured) error {
	data, err := encode(u, mediaJSON)
	if err != nil {
		return err
	}
	k.Object, k.obj, k.Version = bytes.TrimSpace(data), u, u.GroupVersionKind().Version
	return nil
}

// answered notes the answer to an online write of f. Its error is for the client, which must not think that
// what it wrote is known here.
func (l *localWrites) answered(resp *http.Response, id Identity, f *flight) error {
	gr := f.rule.GroupResource()
	l.mu.Lock()
	defer l.mu.Unlock()
	switch code := resp.StatusCode; {
	case code == http.StatusForbidden:
		return l.noteWriter(gr, id, false)
	case code/100 != 2 || resp.Request.URL.Query().Has("dryRun"):
		return nil
	}
	if err := l.noteWriter(gr, id, true); err != nil {
		return err
	}
	obj, err := answeredObject(resp)
	if err != nil {
		l.unknown(f, f.sel.Name)
		return err
	}
	u, _ := obj.(*unstructured.Unstructured)
	if u != nil && (u.GroupVersionKind().Group != gr.Group || u.GetName() == "" || u.GetUID() == "") {
		u = nil
	}
	name := f.sel.Name
	if u != nil {
		name = cmp.Or(name, u.GetName())
	}
	key := keptKey(gr, f.sel.Namespace, name)
	l.offline()
	if have := l.kept[key]; f.written[key] || have != nil && have.local() { // the node's version counts since
		return apierrors.NewConflict(gr, name, errors.New("it was written meanwhile, while the apiserver was out of reach"))
	}
	switch created := resp.StatusCode == http.StatusCreated; {
	case resp.Request.Method == http.MethodDelete && name == "":
		for _, k := range l.kept {
			if k.Resource == gr && (f.sel.Namespace == "" || k.Namespace == f.sel.Namespace) && !k.local() {
				err = errors.Join(err, l.commit(k, nil, false))
			}
		}
	case resp.Request.Method == http.MethodDelete && (u == nil || u.GetDeletionTimestamp() == nil):
		if have := l.kept[key]; have != nil {
			err = l.gone(f, have)
		}
	case u == nil:
		l.unknown(f, name)
	case created:
		err = l.see(f, u, seenCreated, id)
	default:
		err = l.see(f, u, seenWritten, id)
	}
	if err != nil {
		l.unknown(f, name)
	}
	return err
}

// unknown notes that the node does not have the newest version of an object, if it has one at all.
func (l *localWrites) unknown(f *flight, name string) {
	key := keptKey(f.rule.GroupResource(), f.sel.Namespace, name)
	n := kept{Resource: f.rule.GroupResource(), Namespace: f.sel.Namespace, Name: name, Version: f.sel.Version}
	if have := l.kept[key]; have != nil {
		n = *have
	}
	if name == "" || n.local() {
		return
	}
	n.unknown = true
	l.set(key, &n, false)
	// After a restart too: better no version than an old one.
	if err := l.store.update(func(tx *bolt.Tx) error { return tx.Bucket(bucketKept).Delete([]byte(key)) }); err != nil {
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
	if k.local() || k.unknown || answer == nil {
		return !k.unknown
	}
	rv, err := objectRV(answer)
	have, _ := parseRV(k.CoreRV)
	return err == nil && rv < have
}

// get is what an online read of an object is answered with: the node's version if that is newer.
func (l *localWrites) get(req *request, answer runtime.Object, err error) (runtime.Object, error) {
	sel := req.selector()
	if req.flight == nil || !sel.Get || (err != nil && !missing(sel, err)) {
		return answer, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.offline()
	key := keptKey(sel.gvr().GroupResource(), sel.Namespace, sel.Name)
	k := l.kept[key]
	switch {
	case k == nil && req.flight.written[key], k != nil && !k.unknown && k.obj == nil: // deleted here, maybe since the answer was given
		return nil, apierrors.NewNotFound(sel.gvr().GroupResource(), sel.Name)
	case k == nil || !k.newer(answer):
		return answer, err
	case err != nil && k.Creator != req.id && k.Writer != req.id:
		return nil, err
	}
	return k.in(l.c, sel.Version)
}

// getOffline answers a get from what is kept, else as stored does.
func (l *localWrites) getOffline(id Identity, sel selector, stored func() (runtime.Object, error)) (runtime.Object, error) {
	if l == nil || !sel.Get {
		return stored()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	gr := sel.gvr().GroupResource()
	rule, ok := l.rules[gr]
	if !ok {
		return stored()
	}
	off := l.offline()
	k := l.kept[keptKey(gr, sel.Namespace, sel.Name)]
	if k != nil && !k.unknown {
		if k.obj == nil {
			return nil, apierrors.NewNotFound(gr, sel.Name)
		}
		if l.shown(k, id) {
			return k.in(l.c, sel.Version)
		}
	}
	obj, err := stored()
	if k == nil && off && rule.Owned.CreatedHere && apierrors.IsServiceUnavailable(err) {
		return nil, apierrors.NewNotFound(gr, sel.Name)
	}
	return obj, err
}

// shown reports whether id may see k: it made it, or the cache would show it.
func (l *localWrites) shown(k *kept, id Identity) bool {
	if k.Creator == id || k.Writer == id {
		return true
	}
	_, err := l.c.storedObject(id, k.selector())
	return err == nil
}

// list puts the node's versions into the items of a list. stored is of the cache's, all of the last page, which gets those of the
// client's objects that are not in it.
func (l *localWrites) list(req *request, items []runtime.Object, stored, all bool) ([]runtime.Object, error) {
	if l == nil {
		return items, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	gr := req.gvr.GroupResource()
	if _, ok := l.rules[gr]; !ok {
		return items, nil
	}
	off := l.offline()
	counts := func(k *kept, it runtime.Object) bool {
		return k != nil && !k.unknown && (stored || off || k.local() || (it != nil && k.newer(it)))
	}
	in := map[string]bool{}
	var out []runtime.Object
	add := func(k *kept) error {
		if k.obj == nil {
			return nil
		}
		obj, err := k.in(l.c, req.gvr.Version)
		if err == nil && matches(obj, req) {
			out = append(out, obj)
		}
		return err
	}
	for _, it := range items {
		key := ""
		if u, ok := it.(*unstructured.Unstructured); ok {
			key = keptKey(gr, u.GetNamespace(), u.GetName())
		}
		in[key] = true
		if k := l.kept[key]; k == nil && req.flight != nil && req.flight.written[key] {
			continue // deleted here since
		} else if !counts(k, it) {
			out = append(out, it)
		} else if err := add(k); err != nil {
			return nil, err
		}
	}
	for _, key := range slices.Sorted(maps.Keys(l.kept)) {
		if k := l.kept[key]; all && !in[key] && k.Resource == gr && counts(k, nil) && (k.Creator == req.id || k.Writer == req.id) {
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
	for _, key := range slices.Sorted(maps.Keys(l.failed)) {
		if k, f := l.kept[key], l.failed[key]; k != nil && k.Dirty && f.since.Before(before) {
			waiting = append(waiting, Undelivered{k.Resource.String(), k.Namespace, k.Name, f.why, f.since})
		}
	}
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
	if len(keys) == 0 {
		return nil
	}
	if err := dropRecords(l.store, bucketSetAside, slices.Values(keys)); err != nil {
		return err
	}
	maps.DeleteFunc(l.aside, func(id uint64, _ SetAside) bool { return id <= upTo })
	return nil
}

// refused is the answer to a write that is not kept.
func (l *localWrites) refused(why string) error {
	err := apierrors.NewServiceUnavailable("the apiserver is unreachable, and the node does not keep this write: " + why)
	err.ErrStatus.Details = &metav1.StatusDetails{RetryAfterSeconds: int32(l.c.cfg.RetryAfter / time.Second)}
	return err
}
