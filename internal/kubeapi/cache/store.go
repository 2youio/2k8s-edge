package cache

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
)

var (
	bucketTokens  = []byte("tokens")
	bucketIDs     = []byte("ids")
	bucketObjects = []byte("o")
	keyMeta       = []byte("meta")
	keyUsed       = []byte("used")
)

// Store is the on-disk cache: per identity, per selection, the objects of the
// last answer kept current by watch events. Identities never share buckets.
type Store struct {
	db *bolt.DB
}

// tokenRecord is a bearer token the apiserver has accepted, by its hash.
type tokenRecord struct {
	Identity string    `json:"identity"`
	Expiry   time.Time `json:"expiry,omitzero"`
}

// selMeta describes a stored selection.
type selMeta struct {
	Selector selector `json:"selector"`
	// RV is the resourceVersion the stored set is current at.
	RV uint64 `json:"rv"`
	// APIVersion and Kind are of the list, or of the object for a get.
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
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
	RV   string
	Data []byte
}

type change struct {
	Type watch.EventType
	Obj  storedObject
}

// damaged reports whether bbolt's err says that the file is not a sound one.
func damaged(err error) bool {
	return errors.Is(err, berrors.ErrInvalid) || errors.Is(err, berrors.ErrChecksum) ||
		errors.Is(err, berrors.ErrVersionMismatch) || strings.Contains(err.Error(), "file size too small")
}

// OpenStore opens or creates the bbolt file at path. A damaged file is moved
// to path.damaged: the cache fills again.
func OpenStore(path string) (*Store, error) {
	opts := &bolt.Options{Timeout: 5 * time.Second}
	db, err := bolt.Open(path, 0o600, opts)
	if err != nil && damaged(err) {
		log.Printf("cache: %s: %v; starting empty", path, err)
		if err = os.Rename(path, path+".damaged"); err == nil {
			db, err = bolt.Open(path, 0o600, opts)
		}
	}
	if err != nil {
		return nil, err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bucketTokens, bucketIDs} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// Close closes the file.
func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) token(hash string) (tokenRecord, bool, error) {
	var rec tokenRecord
	var found bool
	err := s.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(bucketTokens).Get([]byte(hash))
		if v == nil {
			return nil
		}
		found = true
		return json.Unmarshal(v, &rec)
	})
	return rec, found, err
}

func (s *Store) putToken(hash string, rec tokenRecord) error {
	v, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketTokens).Put([]byte(hash), v)
	})
}

func (s *Store) dropToken(hash string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketTokens).Delete([]byte(hash))
	})
}

// pruneTokens drops the records of tokens expired before now. It returns the
// identities that were one such token; their selections go too.
func (s *Store) pruneTokens(now time.Time) ([]Identity, error) {
	var expired [][]byte
	var gone []Identity
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketTokens).ForEach(func(k, v []byte) error {
			var r tokenRecord
			if json.Unmarshal(v, &r) == nil && (r.Expiry.IsZero() || !r.Expiry.Before(now)) {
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
	return gone, s.db.Update(func(tx *bolt.Tx) error {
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

// record is the stored form of an object: its resourceVersion, NUL, its encoding.
func (o storedObject) record() []byte {
	return slices.Concat([]byte(o.RV), []byte{0}, o.Data)
}

// readRecord copies a record out of the transaction.
func readRecord(k, v []byte) storedObject {
	rv, data, _ := bytes.Cut(v, []byte{0})
	return storedObject{Key: string(k), RV: string(rv), Data: bytes.Clone(data)}
}

func readMeta(b *bolt.Bucket) (selMeta, error) {
	var m selMeta
	v := b.Get(keyMeta)
	if v == nil {
		return m, errors.New("selection without meta")
	}
	return m, json.Unmarshal(v, &m)
}

func writeMeta(b *bolt.Bucket, m selMeta) error {
	v, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return b.Put(keyMeta, v)
}

func (s *Store) meta(id, key string) (selMeta, bool, error) {
	var m selMeta
	var found bool
	err := s.db.View(func(tx *bolt.Tx) error {
		b := selBucket(tx, id, key)
		if b == nil {
			return nil
		}
		found = true
		var err error
		m, err = readMeta(b)
		return err
	})
	return m, found, err
}

// metas lists the selections stored for id.
func (s *Store) metas(id string) ([]selMeta, error) {
	var out []selMeta
	err := s.db.View(func(tx *bolt.Tx) error {
		idb := tx.Bucket(bucketIDs).Bucket([]byte(id))
		if idb == nil {
			return nil
		}
		return idb.ForEachBucket(func(k []byte) error {
			m, err := readMeta(idb.Bucket(k))
			if err != nil {
				return err
			}
			out = append(out, m)
			return nil
		})
	})
	return out, err
}

// objects returns the stored objects of a selection, ordered by key.
func (s *Store) objects(id, key string) ([]storedObject, error) {
	var out []storedObject
	err := s.db.View(func(tx *bolt.Tx) error {
		b := selBucket(tx, id, key)
		if b == nil {
			return nil
		}
		return b.Bucket(bucketObjects).ForEach(func(k, v []byte) error {
			out = append(out, readRecord(k, v))
			return nil
		})
	})
	return out, err
}

// object returns one stored object of a selection.
func (s *Store) object(id, key, objKey string) (storedObject, bool, error) {
	var o storedObject
	var found bool
	err := s.db.View(func(tx *bolt.Tx) error {
		b := selBucket(tx, id, key)
		if b == nil {
			return nil
		}
		if v := b.Bucket(bucketObjects).Get([]byte(objKey)); v != nil {
			o, found = readRecord([]byte(objKey), v), true
		}
		return nil
	})
	return o, found, err
}

// supersededBy reports whether an answer at rv replaces the set: a newer one,
// or an older one to a consistent read sent when the set was at base (0: not
// such a read), as the set has not moved and so the apiserver went back.
func (m selMeta) supersededBy(rv, base uint64) bool {
	return rv > m.RV || (rv < m.RV && base == m.RV)
}

// replace makes objs, current at m.RV, the selection's whole set in one
// transaction and returns the differences; false if m does not supersede it.
func (s *Store) replace(id, key string, m selMeta, objs []storedObject, base uint64, now time.Time) ([]change, bool, error) {
	// Most answers change nothing: find out without the writer's lock.
	if have, found, err := s.meta(id, key); err != nil || (found && !have.supersededBy(m.RV, base)) {
		return nil, false, err
	}
	var changes []change
	replaced := false
	err := s.db.Update(func(tx *bolt.Tx) error {
		b, ob, err := createSelBucket(tx, id, key)
		if err != nil {
			return err
		}
		if b.Get(keyMeta) == nil {
			if err := writeUsed(b, now); err != nil {
				return err
			}
		} else {
			have, err := readMeta(b)
			if err != nil || !have.supersededBy(m.RV, base) {
				return err
			}
			if m.RV < have.RV {
				// Another history: equal resourceVersions mean nothing.
				if err := b.DeleteBucket(bucketObjects); err != nil {
					return err
				}
				if ob, err = b.CreateBucket(bucketObjects); err != nil {
					return err
				}
			}
		}
		keep := make(map[string]struct{}, len(objs))
		for _, o := range objs {
			keep[o.Key] = struct{}{}
			old := ob.Get([]byte(o.Key))
			typ := watch.Added
			if old != nil {
				if rv, _, _ := bytes.Cut(old, []byte{0}); string(rv) == o.RV {
					continue
				}
				typ = watch.Modified
			}
			changes = append(changes, change{Type: typ, Obj: o})
		}
		err = ob.ForEach(func(k, v []byte) error {
			if _, ok := keep[string(k)]; !ok {
				changes = append(changes, change{Type: watch.Deleted, Obj: readRecord(k, v)})
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, ch := range changes {
			if err := applyChange(ob, ch); err != nil {
				return err
			}
		}
		replaced = true
		return writeMeta(b, m)
	})
	return changes, replaced, err
}

func applyChange(ob *bolt.Bucket, ch change) error {
	if ch.Type == watch.Deleted {
		return ob.Delete([]byte(ch.Obj.Key))
	}
	return ob.Put([]byte(ch.Obj.Key), ch.Obj.record())
}

// apply stores one watch event and the selection's new meta.
func (s *Store) apply(id, key string, m selMeta, ch change) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b, ob, err := createSelBucket(tx, id, key)
		if err != nil {
			return err
		}
		if err := applyChange(ob, ch); err != nil {
			return err
		}
		return writeMeta(b, m)
	})
}

// setMeta updates a stored selection's meta, as on a bookmark.
func (s *Store) setMeta(id, key string, m selMeta) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := selBucket(tx, id, key)
		if b == nil {
			return nil
		}
		return writeMeta(b, m)
	})
}

// drop removes a selection, as when its object is gone.
func (s *Store) drop(id, key string) error {
	_, err := s.dropIf(id, key, func(*bolt.Bucket) bool { return true })
	return err
}

// dropUnused removes a selection unless it was used since cutoff.
func (s *Store) dropUnused(id, key string, cutoff time.Time) (bool, error) {
	return s.dropIf(id, key, func(b *bolt.Bucket) bool { return readUsed(b).Before(cutoff) })
}

// dropIf removes a selection cond holds for, and its identity's bucket with
// the last one. It writes only when there is something to remove.
func (s *Store) dropIf(id, key string, cond func(*bolt.Bucket) bool) (bool, error) {
	holds := func(tx *bolt.Tx) bool {
		b := selBucket(tx, id, key)
		return b != nil && cond(b)
	}
	dropped := false
	err := s.db.View(func(tx *bolt.Tx) error {
		dropped = holds(tx)
		return nil
	})
	if err != nil || !dropped {
		return false, err
	}
	err = s.db.Update(func(tx *bolt.Tx) error {
		if dropped = holds(tx); !dropped {
			return nil
		}
		ids := tx.Bucket(bucketIDs)
		idb := ids.Bucket([]byte(id))
		if err := idb.DeleteBucket([]byte(key)); err != nil {
			return err
		}
		if k, _ := idb.Cursor().First(); k == nil {
			return ids.DeleteBucket([]byte(id))
		}
		return nil
	})
	return dropped && err == nil, err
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
	err := s.db.View(func(tx *bolt.Tx) error {
		b := selBucket(tx, id, key)
		stale = b != nil && now.Sub(readUsed(b)) > margin
		return nil
	})
	if err != nil || !stale {
		return err
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		if b := selBucket(tx, id, key); b != nil {
			return writeUsed(b, now)
		}
		return nil
	})
}

type storedSelection struct {
	id  Identity
	sel selector
}

// unused lists the selections of all identities not used since cutoff.
func (s *Store) unused(cutoff time.Time) ([]storedSelection, error) {
	var out []storedSelection
	err := s.db.View(func(tx *bolt.Tx) error {
		ids := tx.Bucket(bucketIDs)
		return ids.ForEachBucket(func(id []byte) error {
			idb := ids.Bucket(id)
			return idb.ForEachBucket(func(k []byte) error {
				b := idb.Bucket(k)
				if !readUsed(b).Before(cutoff) {
					return nil
				}
				m, err := readMeta(b)
				out = append(out, storedSelection{Identity(id), m.Selector})
				return err
			})
		})
	})
	return out, err
}
