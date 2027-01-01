package cache

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	bolt "go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/watch"
)

var (
	bucketTokens  = []byte("tokens")
	bucketIDs     = []byte("ids")
	bucketOpen    = []byte("open") // there while the file is in use
	bucketState   = []byte("state")
	bucketIssued  = []byte("issued")
	bucketReports = []byte("reports")
	bucketObjects = []byte("o")
	keyMeta       = []byte("meta")
	keyUsed       = []byte("used")
)

// Store is the on-disk cache: per identity, per selection, the objects of the
// last answer kept current by watch events. Identities never share buckets.
type Store struct {
	db *bolt.DB
	// crash ends the process on damage met while the file is in use.
	crash  func(any)
	online atomic.Pointer[onlineTime]
}

// crash moves the file at path aside, for an empty start, and panics where no
// one recovers, as net/http does in handlers.
func crash(path string) func(any) {
	return func(r any) {
		stack := debug.Stack()
		err := os.Rename(path, path+".damaged")
		go panic(fmt.Sprintf("%v: %v (moving it aside: %v)\n%s", errDamaged, r, err, stack))
		select {}
	}
}

// View runs fn in a read transaction, for other packages' own top-level buckets.
func (s *Store) View(fn func(*bolt.Tx) error) error { return s.view(fn) }

// Update is View's write transaction.
func (s *Store) Update(fn func(*bolt.Tx) error) error { return s.update(fn) }

// Ping returns an error if the store cannot be read.
func (s *Store) Ping() error { return s.view(func(*bolt.Tx) error { return nil }) }

func (s *Store) view(fn func(*bolt.Tx) error) error { return s.run(s.db.View, fn) }

func (s *Store) update(fn func(*bolt.Tx) error) error {
	return s.run(s.db.Update, func(tx *bolt.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		return stamp(tx)
	})
}

// Each transaction puts its ID in the file. If the last one's is not there, a version that knows nothing of it has
// written since, as it does whenever it opens the file. A new epoch then begins, as in a new file.
const (
	stateStamp = "stamp"
	stateEpoch = "epoch"
	// statePrevious is the epoch of the damaged file that this one is in place of.
	statePrevious = "previous-epoch"
)

func stamp(tx *bolt.Tx) error {
	return tx.Bucket(bucketState).Put([]byte(stateStamp), strconv.AppendInt(nil, int64(tx.ID()), 10))
}

// epochAt returns the epoch if the transaction id put its ID in the file, else "".
func epochAt(tx *bolt.Tx, id int) string {
	state := tx.Bucket(bucketState)
	if state == nil || string(state.Get([]byte(stateStamp))) != strconv.Itoa(id) {
		return ""
	}
	return string(state.Get([]byte(stateEpoch)))
}

// newEpoch begins one. A fresh file is maybe in place of a damaged one, which this or an earlier start has moved aside.
func newEpoch(tx *bolt.Tx, path string, fresh bool) error {
	previous := ""
	if fresh {
		previous = epochOf(path + ".damaged")
	}
	state := tx.Bucket(bucketState)
	return errors.Join(state.Put([]byte(stateEpoch), []byte(uuid.NewUUID())), state.Put([]byte(statePrevious), []byte(previous)))
}

// epochOf returns the epoch of a damaged file, "" if it cannot be told.
func epochOf(path string) (epoch string) {
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	defer func() {
		if recover() != nil {
			epoch = ""
		}
	}()
	db, err := bolt.Open(path, fileMode, &bolt.Options{Timeout: 5 * time.Second, ReadOnly: true})
	if err != nil {
		return ""
	}
	defer db.Close()
	_ = db.View(func(tx *bolt.Tx) error {
		epoch = epochAt(tx, tx.ID())
		return nil
	})
	return epoch
}

// follows reports whether only versions that stamp have written the cache since its epoch was the given one, and
// returns the present one.
func (s *Store) follows(known string) (epoch string, ok bool, err error) {
	err = s.view(func(tx *bolt.Tx) error {
		state := tx.Bucket(bucketState)
		epoch = string(state.Get([]byte(stateEpoch)))
		ok = known == epoch || known == string(state.Get([]byte(statePrevious)))
		return nil
	})
	return epoch, ok, err
}

func (s *Store) run(tx func(func(*bolt.Tx) error) error, fn func(*bolt.Tx) error) error {
	defer func() {
		if r := recover(); r != nil {
			s.crash(r)
		}
	}()
	return tx(fn)
}

// tokenRecord is a bearer token the apiserver has accepted or refused, by its hash.
type tokenRecord struct {
	Identity string    `json:"identity"`
	Expiry   time.Time `json:"expiry,omitzero"`
	// Refused is of a token the apiserver has refused since: offline its signature is not enough.
	Refused bool `json:"refused,omitempty"`
}

// selMeta describes a stored selection.
type selMeta struct {
	Selector selector `json:"selector"`
	// RV is the resourceVersion the stored set is current at.
	RV uint64 `json:"rv"`
	// APIVersion and Kind are of the list, or of the object for a get.
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	// Missing is of a get that found no object, or of a list of an API that is not served: there
	// is no set, but this can be told offline.
	Missing bool `json:"missing,omitempty"`
	// Since is of a get that found no object: copies with a resourceVersion up to this are older.
	Since uint64 `json:"since,omitempty"`
	// Deleted is of a mark made by a delete, not by a get: it matters only as long as there are such copies.
	Deleted bool `json:"deleted,omitempty"`
	// Written is of a get that the client has not sent: it has written the object, which its stored lists lack.
	Written bool `json:"written,omitempty"`
	// Deleting is of a get whose object is being deleted: a write may be the end of it.
	Deleting bool `json:"deleting,omitempty"`
}

// stored reports whether m is of a stored set: those always have a kind.
func (m selMeta) stored() bool { return m.Kind != "" }

func (m selMeta) gvk() schema.GroupVersionKind {
	return schema.FromAPIVersionAndKind(m.APIVersion, m.Kind)
}

func newMeta(s selector, gvk schema.GroupVersionKind, rv uint64) selMeta {
	apiVersion, kind := gvk.ToAPIVersionAndKind()
	return selMeta{Selector: s, RV: rv, APIVersion: apiVersion, Kind: kind}
}

type storedObject struct {
	Key  string // namespace/name
	Data []byte
}

type change struct {
	Type watch.EventType
	Obj  storedObject
	// Old is what the object was, set by Store.replace and Store.apply.
	Old []byte
}

// errDamaged says that a cache file cannot be used any more.
var errDamaged = errors.New("damaged cache file")

// fileMode lets only the owner at the Secrets and tokens in the file.
const fileMode = 0o600

// openSound opens the file, creates its buckets and runs then, if there is one. After an unclean stop
// it checks all of the file: bbolt panics on a bad page, or faults past its end.
func openSound(path string, buckets [][]byte, then func(*bolt.Tx) error) (db *bolt.DB, err error) {
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	var file *os.File
	defer func() {
		if r := recover(); r != nil {
			_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN) // the mapping that stays would keep it
			file.Close()
			db, err = nil, fmt.Errorf("%w: %v", errDamaged, r)
		}
	}()
	if err := os.Chmod(path, fileMode); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	db, err = bolt.Open(path, fileMode, &bolt.Options{Timeout: 5 * time.Second, OpenFile: func(name string, flag int, mode os.FileMode) (*os.File, error) {
		var err error
		file, err = os.OpenFile(name, flag, mode)
		return file, err
	}})
	if err != nil {
		if errors.Is(err, berrors.ErrInvalid) || errors.Is(err, berrors.ErrChecksum) ||
			errors.Is(err, berrors.ErrVersionMismatch) || strings.Contains(err.Error(), "file size too small") {
			err = fmt.Errorf("%w: %w", errDamaged, err)
		}
		return nil, err
	}
	if err = db.View(func(tx *bolt.Tx) error { return check(tx, path) }); err == nil {
		err = db.Update(func(tx *bolt.Tx) error {
			first, _ := tx.Cursor().First()
			for _, b := range buckets {
				if _, err := tx.CreateBucketIfNotExists(b); err != nil {
					return err
				}
			}
			if epochAt(tx, tx.ID()-1) == "" {
				if err := newEpoch(tx, path, first == nil); err != nil {
					return err
				}
			}
			if then != nil {
				if err := then(tx); err != nil {
					return err
				}
			}
			return stamp(tx)
		})
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// check looks for damage: a cut-off file, or after an unclean stop any other.
func check(tx *bolt.Tx, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Size() < tx.Size() {
		return fmt.Errorf("%w: cut off at %d of %d bytes", errDamaged, st.Size(), tx.Size())
	}
	if tx.Bucket(bucketOpen) == nil {
		return nil
	}
	// A sector the disk cannot read is an error here, but a fault in Check.
	_, bad := io.CopyBuffer(struct{ io.Writer }{io.Discard}, io.LimitReader(f, tx.Size()), make([]byte, 1<<20))
	if bad == nil {
		for err := range tx.Check() { // to the end: it would block otherwise
			bad = cmp.Or(bad, err)
		}
	}
	if bad != nil {
		return fmt.Errorf("%w: %w", errDamaged, bad)
	}
	return nil
}

// dropObsolete drops the selections stored in protobuf whose type client-go
// has no more: they cannot be decoded.
func dropObsolete(tx *bolt.Tx) error {
	_, err := dropWhere(tx, func(b *bolt.Bucket, m selMeta) bool {
		if builtin(itemGVK(m.gvk())) {
			return false
		}
		_, v := b.Bucket(bucketObjects).Cursor().First()
		return bytes.HasPrefix(v, protoMagic)
	})
	return err
}

// OpenStore opens or creates the bbolt file at path. A damaged file is moved
// to path.damaged: the cache fills again.
func OpenStore(path string) (*Store, error) {
	buckets := [][]byte{bucketTokens, bucketIDs, bucketOpen, bucketState, bucketIssued, bucketReports}
	s, err := openFile(path, buckets, dropObsolete, log.Printf)
	if err != nil {
		return nil, err
	}
	if err := s.loadOnline(); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
}

// openFile is openSound, with an empty file in place of a damaged one.
func openFile(path string, buckets [][]byte, then func(*bolt.Tx) error, logf func(string, ...any)) (*Store, error) {
	db, err := openSound(path, buckets, then)
	if errors.Is(err, errDamaged) {
		logf("cache: %s: %v; starting empty", path, err)
		if err = os.Rename(path, path+".damaged"); err == nil {
			db, err = openSound(path, buckets, then)
		}
	}
	if err != nil {
		return nil, err
	}
	return &Store{db: db, crash: crash(path)}, nil
}

// Close closes the file, marked as closed cleanly.
func (s *Store) Close() error {
	err := s.update(func(tx *bolt.Tx) error { return tx.DeleteBucket(bucketOpen) })
	return errors.Join(err, s.db.Close())
}

// token returns the record of a token accepted or refused, a zero one if there is none.
func (s *Store) token(hash string) (rec tokenRecord, err error) {
	err = s.record(bucketTokens, hash, &rec)
	return rec, err
}

func (s *Store) putToken(hash string, rec tokenRecord) error {
	return s.putRecord(bucketTokens, hash, rec)
}

// pruneTokens drops the records of tokens expired before now. It returns the
// identities that were one such token; their selections go too.
func (s *Store) pruneTokens(now time.Time) ([]Identity, error) {
	var expired [][]byte
	var gone []Identity
	err := s.view(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketTokens).ForEach(func(k, v []byte) error {
			var r tokenRecord
			mustDecode(v, &r)
			if r.Expiry.IsZero() || !r.Expiry.Before(now) {
				return nil
			}
			expired = append(expired, bytes.Clone(k))
			if strings.HasPrefix(r.Identity, opaquePrefix) {
				gone = append(gone, Identity(r.Identity))
			}
			return nil
		})
	})
	if err != nil || len(expired) == 0 {
		return nil, err
	}
	return gone, s.update(func(tx *bolt.Tx) error {
		for _, k := range expired {
			if err := tx.Bucket(bucketTokens).Delete(k); err != nil {
				return err
			}
		}
		ids := tx.Bucket(bucketIDs)
		for _, id := range gone {
			if ids.Bucket([]byte(id)) == nil {
				continue
			}
			if err := ids.DeleteBucket([]byte(id)); err != nil {
				return err
			}
		}
		return nil
	})
}

// record reads the record under key into v, which stays as it is if there is none.
func (s *Store) record(bucket []byte, key string, v any) error {
	return s.view(func(tx *bolt.Tx) error {
		if data := tx.Bucket(bucket).Get([]byte(key)); data != nil {
			mustDecode(data, v)
		}
		return nil
	})
}

func (s *Store) putRecord(bucket []byte, key string, v any) error {
	return s.update(func(tx *bolt.Tx) error { return putJSON(tx.Bucket(bucket), key, v) })
}

func putJSON(b *bolt.Bucket, key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return b.Put([]byte(key), data)
}

// issued returns the token kept under key, a zero one if there is none.
func (s *Store) issued(key string) (t issuedToken, err error) {
	err = s.record(bucketIssued, key, &t)
	return t, err
}

// putIssued keeps t under key, unless what is there expires later.
func (s *Store) putIssued(key string, t issuedToken) error {
	if have, err := s.issued(key); err != nil || have.Expiry.After(t.Expiry) {
		return err
	}
	return s.putRecord(bucketIssued, key, t)
}

// records returns the records of a bucket by their keys.
func records[K ~string, V any](s *Store, bucket []byte) (map[K]V, error) {
	out := map[K]V{}
	err := s.view(func(tx *bolt.Tx) error {
		return tx.Bucket(bucket).ForEach(func(k, data []byte) error {
			var v V
			mustDecode(data, &v)
			out[K(k)] = v
			return nil
		})
	})
	return out, err
}

func dropRecords[K ~string](s *Store, bucket []byte, keys iter.Seq[K]) error {
	for range keys {
		return s.update(func(tx *bolt.Tx) error {
			for k := range keys {
				if err := tx.Bucket(bucket).Delete([]byte(k)); err != nil {
					return err
				}
			}
			return nil
		})
	}
	return nil // no write for nothing
}

// newestOfAny returns the newest version of an object that is stored for anyone, nil if none is.
func (s *Store) newestOfAny(gvr schema.GroupVersionResource, objKey string) (data []byte, err error) {
	err = s.view(func(tx *bolt.Tx) error {
		sels, err := selections(tx, func(_ *bolt.Bucket, m selMeta) bool { return m.Selector.gvr() == gvr })
		var rv uint64
		for _, sel := range sels {
			v := selBucket(tx, string(sel.id), sel.sel.key()).Bucket(bucketObjects).Get([]byte(objKey))
			if v != nil && sel.rv >= rv {
				data, rv = bytes.Clone(v), sel.rv
			}
		}
		return err
	})
	return data, err
}

// selBucket returns the selection's bucket, nil when it is not stored.
func selBucket(tx *bolt.Tx, id, key string) *bolt.Bucket {
	idb := tx.Bucket(bucketIDs).Bucket([]byte(id))
	if idb == nil {
		return nil
	}
	return idb.Bucket([]byte(key))
}

// createSelBucket returns the selection's bucket and its objects bucket.
func createSelBucket(tx *bolt.Tx, id, key string) (b, objects *bolt.Bucket, err error) {
	idb, err := tx.Bucket(bucketIDs).CreateBucketIfNotExists([]byte(id))
	if err != nil {
		return nil, nil, err
	}
	if b, err = idb.CreateBucketIfNotExists([]byte(key)); err != nil {
		return nil, nil, err
	}
	objects, err = b.CreateBucketIfNotExists(bucketObjects)
	return b, objects, err
}

// readObject copies an object out of the transaction.
func readObject(k, v []byte) storedObject {
	return storedObject{Key: string(k), Data: bytes.Clone(v)}
}

func readMeta(b *bolt.Bucket) selMeta {
	var m selMeta
	mustDecode(b.Get(keyMeta), &m)
	return m
}

// mustDecode decodes a record of the store's own; one that it cannot is damage.
func mustDecode(v []byte, into any) {
	if err := json.Unmarshal(v, into); err != nil {
		panic(err)
	}
}

func writeMeta(b *bolt.Bucket, m selMeta) error { return putJSON(b, string(keyMeta), m) }

// meta returns a selection's meta, zero when it is not stored.
func (s *Store) meta(id, key string) (selMeta, error) {
	var m selMeta
	err := s.view(func(tx *bolt.Tx) error {
		if b := selBucket(tx, id, key); b != nil {
			m = readMeta(b)
		}
		return nil
	})
	return m, err
}

// metas lists the selections stored for id.
func (s *Store) metas(id string) ([]selMeta, error) {
	var out []selMeta
	err := s.view(func(tx *bolt.Tx) error {
		each(tx, id, func(_ *bolt.Bucket, m selMeta) { out = append(out, m) })
		return nil
	})
	return out, err
}

// each calls fn with id's stored selections, or those whose keys start with one of prefixes.
func each(tx *bolt.Tx, id string, fn func(*bolt.Bucket, selMeta), prefixes ...string) {
	idb := tx.Bucket(bucketIDs).Bucket([]byte(id))
	if idb == nil {
		return
	}
	if len(prefixes) == 0 {
		prefixes = []string{""}
	}
	cur := idb.Cursor()
	for _, p := range prefixes {
		prefix := []byte(p)
		for k, _ := cur.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = cur.Next() {
			b := idb.Bucket(k)
			fn(b, readMeta(b))
		}
	}
}

// errSetGone is of a set dropped since the caller learned of it.
var errSetGone = apierrors.NewResourceExpired("the cached set is gone")

// objects returns the stored objects of a selection, ordered by key.
func (s *Store) objects(id, key string) ([]storedObject, error) {
	var out []storedObject
	err := s.view(func(tx *bolt.Tx) error {
		b := selBucket(tx, id, key)
		if b == nil {
			return errSetGone
		}
		return b.Bucket(bucketObjects).ForEach(func(k, v []byte) error {
			out = append(out, readObject(k, v))
			return nil
		})
	})
	return out, err
}

// decoded is objects, decoded.
func (s *Store) decoded(id, key string) ([]runtime.Object, error) {
	stored, err := s.objects(id, key)
	if err != nil {
		return nil, err
	}
	out := make([]runtime.Object, 0, len(stored))
	for _, o := range stored {
		obj, err := decode(o.Data)
		if err != nil {
			return nil, err
		}
		out = append(out, obj)
	}
	return out, nil
}

// object returns one stored object of a selection as encoded, nil if it has none.
func (s *Store) object(id, key, objKey string) ([]byte, error) {
	var data []byte
	err := s.view(func(tx *bolt.Tx) error {
		if b := selBucket(tx, id, key); b != nil {
			data = bytes.Clone(b.Bucket(bucketObjects).Get([]byte(objKey)))
		}
		return nil
	})
	return data, err
}

// supersededBy reports whether an answer at rv replaces the set: a newer one,
// or an older one to a consistent read sent when the set was at base (0: not
// such a read), as the set has not moved and so the apiserver went back.
func (m selMeta) supersededBy(rv, base uint64) bool {
	return rv > m.RV || (rv < m.RV && base == m.RV)
}

// replacement is the outcome of Store.replace.
type replacement struct {
	meta    selMeta // of the stored set as it is now
	changes []change
	// stale are other selections dropped as of a history since replaced.
	stale []storedSelection
}

// replace makes objs, current at m.RV, the selection's whole set in one
// transaction, if m supersedes it. When that shows that the apiserver went
// back, what is stored of the resource from later goes too.
func (s *Store) replace(id, key string, m selMeta, objs []storedObject, base uint64, now time.Time) (replacement, error) {
	// Most answers change nothing: find out without the writer's lock.
	if have, err := s.meta(id, key); err != nil || (have.stored() && !have.supersededBy(m.RV, base)) {
		return replacement{meta: have}, err
	}
	out := replacement{meta: m}
	err := s.update(func(tx *bolt.Tx) error {
		if b := selBucket(tx, id, key); m.Written && (b == nil || !readMeta(b).Written) {
			if err := makeRoom(tx, id, maxWritten, func(m selMeta) bool { return m.Written }); err != nil {
				return err
			}
		}
		b, ob, err := createSelBucket(tx, id, key)
		if err != nil {
			return err
		}
		var have selMeta
		if b.Get(keyMeta) == nil {
			if err := writeUsed(b, now); err != nil {
				return err
			}
		} else {
			have = readMeta(b)
			if !have.supersededBy(m.RV, base) {
				out.meta = have
				return nil
			}
		}
		keep := make(map[string]struct{}, len(objs))
		for _, o := range objs {
			keep[o.Key] = struct{}{}
			old := ob.Get([]byte(o.Key))
			ch := change{Type: watch.Added, Obj: o}
			if old != nil {
				// Not by resourceVersion: it may be missing, or of another history.
				if bytes.Equal(old, o.Data) {
					continue
				}
				ch.Type, ch.Old = watch.Modified, bytes.Clone(old)
			}
			out.changes = append(out.changes, ch)
		}
		err = ob.ForEach(func(k, v []byte) error {
			if _, ok := keep[string(k)]; !ok {
				out.changes = append(out.changes, change{Type: watch.Deleted, Obj: readObject(k, v)})
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, ch := range out.changes {
			if err := applyChange(tx, id, m.Selector, ob, ch); err != nil {
				return err
			}
		}
		if err := writeMeta(b, m); err != nil {
			return err
		}
		if m.RV < have.RV {
			present := m.RV // of the new history
			if m.Selector.Get {
				present = have.RV - 1 // m.RV is only the object's last change
			}
			out.stale, err = dropLater(tx, m.Selector.gvr(), present)
		}
		return err
	})
	if err != nil {
		return replacement{}, err
	}
	return out, nil
}

// dropLater drops all identities' selections of gvr later than rv, and marks made later.
func dropLater(tx *bolt.Tx, gvr schema.GroupVersionResource, rv uint64) ([]storedSelection, error) {
	return dropWhere(tx, func(_ *bolt.Bucket, m selMeta) bool {
		return m.Selector.gvr() == gvr && max(m.RV, m.Since) > rv
	})
}

// dropWhere drops the selections of all identities that cond holds for.
func dropWhere(tx *bolt.Tx, cond func(*bolt.Bucket, selMeta) bool) ([]storedSelection, error) {
	dropped, err := selections(tx, cond)
	if err != nil {
		return nil, err
	}
	for _, o := range dropped {
		if err := dropBucket(tx, string(o.id), o.sel.key()); err != nil {
			return nil, err
		}
	}
	return dropped, nil
}

// applyChange applies ch to ob, the objects of id's selection sel. One that is stored is not missing, unless
// it is an old copy.
func applyChange(tx *bolt.Tx, id string, sel selector, ob *bolt.Bucket, ch change) error {
	if ch.Type == watch.Deleted {
		return ob.Delete([]byte(ch.Obj.Key))
	}
	if err := ob.Put([]byte(ch.Obj.Key), ch.Obj.Data); err != nil || (sel.Get && sel.Subresource == "") {
		return err
	}
	get := selector{Get: true, Group: sel.Group, Version: sel.Version, Resource: sel.Resource}
	get.Namespace, get.Name, _ = strings.Cut(ch.Obj.Key, "/")
	key := get.key()
	b := selBucket(tx, id, key)
	if b == nil {
		return nil
	}
	if m := readMeta(b); !m.Missing || m.hides(ch.Obj.Data) {
		return nil
	}
	return dropBucket(tx, id, key)
}

// apply stores the selection's new meta and the changes that lead to it, none
// for a bookmark, if the set is still there. It sets their Old.
func (s *Store) apply(id, key string, m selMeta, changes ...change) error {
	return s.update(func(tx *bolt.Tx) error {
		b := selBucket(tx, id, key)
		if b == nil || !readMeta(b).stored() {
			return errSetGone
		}
		ob := b.Bucket(bucketObjects)
		for i, ch := range changes {
			changes[i].Old = bytes.Clone(ob.Get([]byte(ch.Obj.Key)))
			if err := applyChange(tx, id, m.Selector, ob, ch); err != nil {
				return err
			}
		}
		return writeMeta(b, m)
	})
}

// Bounds per identity of what is kept: marks of reads, marks of deletes, and objects written. They are apart so that a
// client that writes or deletes many objects does not lose what it asks for when it starts.
const (
	maxMissing = 100
	maxGone    = 500
	maxWritten = 500
)

// markMissing keeps that sel found no object, or no such API, instead of what is stored for it; see selMeta.Since.
// Beyond the limit the mark longest unused goes. A list's set stays: what the client has been shown is worth more.
func (s *Store) markMissing(id string, sel selector, since uint64, deleted bool, now time.Time) error {
	key := sel.key()
	known := func(m selMeta) bool {
		return (m.Missing && m.Since >= since && (deleted || !m.Deleted)) || (!sel.Get && m.stored())
	}
	if have, err := s.meta(id, key); err != nil || known(have) {
		return err
	}
	return s.update(func(tx *bolt.Tx) error {
		if b := selBucket(tx, id, key); b != nil && known(readMeta(b)) {
			return nil
		}
		var have selMeta
		if b := selBucket(tx, id, key); b != nil {
			have = readMeta(b)
		}
		if have.Missing { // what either has told holds
			since, deleted = max(since, have.Since), deleted && have.Deleted
		}
		if !have.Missing || have.Deleted != deleted {
			limit := maxMissing
			if deleted {
				limit = maxGone
			}
			if err := makeRoom(tx, id, limit, func(m selMeta) bool { return m.Missing && m.Deleted == deleted }); err != nil {
				return err
			}
		}
		b, ob, err := createSelBucket(tx, id, key)
		if err != nil {
			return err
		}
		if b.Get(keyUsed) == nil {
			if err := writeUsed(b, now); err != nil {
				return err
			}
		}
		if err := ob.Delete([]byte(objectKey(sel.Namespace, sel.Name))); err != nil {
			return err
		}
		return writeMeta(b, selMeta{Selector: sel, Missing: true, Since: since, Deleted: deleted})
	})
}

// makeRoom drops id's selection longest unused of those that are such, if there are as many as may be.
func makeRoom(tx *bolt.Tx, id string, limit int, such func(selMeta) bool) error {
	have := 0
	var oldest string
	var used time.Time
	each(tx, id, func(b *bolt.Bucket, m selMeta) {
		if !such(m) {
			return
		}
		if u := readUsed(b); have == 0 || u.Before(used) {
			oldest, used = m.Selector.key(), u
		}
		have++
	})
	if have < limit {
		return nil
	}
	return dropBucket(tx, id, oldest)
}

// missingMarks are the keys of id's marks that a write to sel may make wrong: that of the get sel,
// or with no name all of its resource and namespace, and those of lists of its resource.
func missingMarks(tx *bolt.Tx, id string, sel selector) (keys []string) {
	get := sel.key()
	if sel.Name == "" {
		get = sel.getPrefix()
	}
	each(tx, id, func(_ *bolt.Bucket, m selMeta) {
		if m.Missing {
			keys = append(keys, m.Selector.key())
		}
	}, get, sel.listPrefix())
	return keys
}

// storedCopy is the object of the get sel in the newest other set of id that has it, and the resourceVersion of that
// set, 0 if there is none.
func (s *Store) storedCopy(id string, sel selector) (rv uint64, data []byte, err error) {
	objKey, own := []byte(objectKey(sel.Namespace, sel.Name)), sel.key()
	err = s.view(func(tx *bolt.Tx) error {
		each(tx, id, func(b *bolt.Bucket, m selMeta) {
			if m.RV <= rv || m.Selector.key() == own {
				return
			}
			if d := b.Bucket(bucketObjects).Get(objKey); d != nil {
				rv, data = m.RV, d
			}
		}, sel.getPrefix()+sel.Name+keySep, sel.listPrefix())
		data = bytes.Clone(data)
		return nil
	})
	return rv, data, err
}

// hides reports whether the object data is older than the answer that m is of.
func (m selMeta) hides(data []byte) bool {
	if !m.Missing {
		return false
	}
	obj, err := decode(data)
	if err != nil {
		return false
	}
	rv, err := objectRV(obj)
	return err == nil && rv <= m.Since
}

// hasMissing reports whether id has any missingMarks of sel.
func (s *Store) hasMissing(id string, sel selector) (has bool, err error) {
	err = s.view(func(tx *bolt.Tx) error {
		has = len(missingMarks(tx, id, sel)) > 0
		return nil
	})
	return has, err
}

// asked notes that the client has sent the get under key itself; see selMeta.Written. It writes only the first time.
func (s *Store) asked(id, key string) error {
	if m, err := s.meta(id, key); err != nil || !m.Written {
		return err
	}
	return s.update(func(tx *bolt.Tx) error {
		b := selBucket(tx, id, key)
		if b == nil {
			return nil
		}
		m := readMeta(b)
		m.Written = false
		return writeMeta(b, m)
	})
}

// listed is a stored list, and whether it has an object asked about.
type listed struct {
	selMeta
	has bool
}

// about returns what id has stored that may tell of the get sel: its own set or mark, and the lists of its resource.
func (s *Store) about(id string, sel selector) (own selMeta, lists []listed, err error) {
	objKey := []byte(objectKey(sel.Namespace, sel.Name))
	err = s.view(func(tx *bolt.Tx) error {
		if b := selBucket(tx, id, sel.key()); b != nil {
			own = readMeta(b)
		}
		each(tx, id, func(b *bolt.Bucket, m selMeta) {
			if s := m.Selector; m.stored() && !s.Get && (s.Namespace == "" || s.Namespace == sel.Namespace) {
				lists = append(lists, listed{m, b.Bucket(bucketObjects).Get(objKey) != nil})
			}
		}, sel.listPrefix())
		return nil
	})
	return own, lists, err
}

// dropMissing drops id's missingMarks of sel. It writes only when there are any.
func (s *Store) dropMissing(id string, sel selector) error {
	if has, err := s.hasMissing(id, sel); err != nil || !has {
		return err
	}
	return s.update(func(tx *bolt.Tx) error {
		for _, k := range missingMarks(tx, id, sel) {
			if err := dropBucket(tx, id, k); err != nil {
				return err
			}
		}
		return nil
	})
}

// drop removes a selection, as when its object is gone.
func (s *Store) drop(id, key string) error {
	_, err := s.dropIf(id, key, func(*bolt.Bucket) bool { return true })
	return err
}

// dropMissingLists drops id's marks that the API of sel is not served.
func (s *Store) dropMissingLists(id string, sel selector) error {
	return s.dropOf(id, func(_ *bolt.Bucket, m selMeta) bool { return m.Missing }, sel.listPrefix())
}

// dropOf removes id's selections that cond holds for, of those whose keys start with one of prefixes. It writes only
// when there are any.
func (s *Store) dropOf(id string, cond func(*bolt.Bucket, selMeta) bool, prefixes ...string) error {
	find := func(tx *bolt.Tx) (keys []string) {
		each(tx, id, func(b *bolt.Bucket, m selMeta) {
			if cond(b, m) {
				keys = append(keys, m.Selector.key())
			}
		}, prefixes...)
		return keys
	}
	found := false
	err := s.view(func(tx *bolt.Tx) error {
		found = len(find(tx)) > 0
		return nil
	})
	if err != nil || !found {
		return err
	}
	return s.update(func(tx *bolt.Tx) error {
		for _, k := range find(tx) {
			if err := dropBucket(tx, id, k); err != nil {
				return err
			}
		}
		return nil
	})
}

// dropMark drops id's mark that there is no object of the get sel.
func (s *Store) dropMark(id string, sel selector) error {
	_, err := s.dropIf(id, sel.key(), func(b *bolt.Bucket) bool { return readMeta(b).Missing })
	return err
}

// dropFound removes a selection unless it is of a get that found no object.
func (s *Store) dropFound(id, key string) error {
	_, err := s.dropIf(id, key, func(b *bolt.Bucket) bool { return !readMeta(b).Missing })
	return err
}

// dropUnused removes a selection unless it was used since cutoff.
func (s *Store) dropUnused(id, key string, cutoff time.Time) (bool, error) {
	return s.dropIf(id, key, func(b *bolt.Bucket) bool { return readUsed(b).Before(cutoff) })
}

// dropIf removes a selection cond holds for. It writes only when there is
// something to remove.
func (s *Store) dropIf(id, key string, cond func(*bolt.Bucket) bool) (bool, error) {
	holds := func(tx *bolt.Tx) bool {
		b := selBucket(tx, id, key)
		return b != nil && cond(b)
	}
	dropped := false
	err := s.view(func(tx *bolt.Tx) error {
		dropped = holds(tx)
		return nil
	})
	if err != nil || !dropped {
		return false, err
	}
	err = s.update(func(tx *bolt.Tx) error {
		if dropped = holds(tx); !dropped {
			return nil
		}
		return dropBucket(tx, id, key)
	})
	return dropped && err == nil, err
}

// dropBucket removes a stored selection, and its identity's bucket with the last.
func dropBucket(tx *bolt.Tx, id, key string) error {
	ids := tx.Bucket(bucketIDs)
	idb := ids.Bucket([]byte(id))
	if err := idb.DeleteBucket([]byte(key)); err != nil {
		return err
	}
	if k, _ := idb.Cursor().First(); k == nil {
		return ids.DeleteBucket([]byte(id))
	}
	return nil
}

func writeUsed(b *bolt.Bucket, t time.Time) error {
	return b.Put(keyUsed, strconv.AppendInt(nil, t.Unix(), 10))
}

// readUsed is when the selection was last asked for, within touch's margin.
func readUsed(b *bolt.Bucket) time.Time {
	secs, _ := strconv.ParseInt(string(b.Get(keyUsed)), 10, 64)
	return time.Unix(secs, 0)
}

// touch records that a stored selection is in use, at most once every margin.
func (s *Store) touch(id, key string, now time.Time, margin time.Duration) error {
	stale := false
	err := s.view(func(tx *bolt.Tx) error {
		b := selBucket(tx, id, key)
		stale = b != nil && now.Sub(readUsed(b)) > margin
		return nil
	})
	if err != nil || !stale {
		return err
	}
	return s.update(func(tx *bolt.Tx) error {
		if b := selBucket(tx, id, key); b != nil {
			return writeUsed(b, now)
		}
		return nil
	})
}

type storedSelection struct {
	id  Identity
	sel selector
	rv  uint64 // the set is current at
	// missing and deleted are selMeta's.
	missing, deleted bool
}

// unused lists the selections of all identities not used since cutoff.
func (s *Store) unused(cutoff time.Time) (out []storedSelection, err error) {
	err = s.view(func(tx *bolt.Tx) error {
		out, err = selections(tx, func(b *bolt.Bucket, _ selMeta) bool { return readUsed(b).Before(cutoff) })
		return err
	})
	return out, err
}

// selections lists the selections of all identities that keep.
func selections(tx *bolt.Tx, keep func(*bolt.Bucket, selMeta) bool) ([]storedSelection, error) {
	var out []storedSelection
	ids := tx.Bucket(bucketIDs)
	err := ids.ForEachBucket(func(id []byte) error {
		idb := ids.Bucket(id)
		return idb.ForEachBucket(func(k []byte) error {
			b := idb.Bucket(k)
			if m := readMeta(b); keep(b, m) {
				out = append(out, storedSelection{Identity(id), m.Selector, m.RV, m.Missing, m.Deleted})
			}
			return nil
		})
	})
	return out, err
}

// identities are those that have anything stored.
func (s *Store) identities() (ids []string, err error) {
	err = s.view(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketIDs).ForEachBucket(func(id []byte) error {
			ids = append(ids, string(id))
			return nil
		})
	})
	return ids, err
}
