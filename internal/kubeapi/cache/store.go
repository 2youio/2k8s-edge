package cache

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"time"

	bolt "go.etcd.io/bbolt"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
)

var (
	bucketTokens  = []byte("tokens")
	bucketIDs     = []byte("ids")
	bucketObjects = []byte("o")
	keyMeta       = []byte("meta")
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
	// Stored is when an answer last filled the set.
	Stored time.Time `json:"stored"`
}

func (m selMeta) gvk() schema.GroupVersionKind {
	return schema.FromAPIVersionAndKind(m.APIVersion, m.Kind)
}

func newMeta(s selector, gvk schema.GroupVersionKind, rv uint64, now time.Time) selMeta {
	apiVersion, kind := gvk.ToAPIVersionAndKind()
	return selMeta{Selector: s, RV: rv, APIVersion: apiVersion, Kind: kind, Stored: now}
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

// OpenStore opens or creates the bbolt file at path.
func OpenStore(path string) (*Store, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 5 * time.Second})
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

// putToken records hash and drops records expired before now.
func (s *Store) putToken(hash string, rec tokenRecord, now time.Time) error {
	v, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketTokens)
		var expired [][]byte
		err := b.ForEach(func(k, v []byte) error {
			var r tokenRecord
			if json.Unmarshal(v, &r) != nil || (!r.Expiry.IsZero() && r.Expiry.Before(now)) {
				expired = append(expired, bytes.Clone(k))
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, k := range expired {
			if err := b.Delete(k); err != nil {
				return err
			}
		}
		return b.Put([]byte(hash), v)
	})
}

func (s *Store) dropToken(hash string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketTokens).Delete([]byte(hash))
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

// supersedes reports whether an answer at m may replace the set at have. A
// repeated get renews its entry (see pruneGets).
func (m selMeta) supersedes(have selMeta) bool {
	return m.RV > have.RV || (m.Selector.Get && m.RV == have.RV && m.Stored.Sub(have.Stored) > 24*time.Hour)
}

// replace makes objs, current at m.RV, the selection's whole set in one
// transaction and returns the differences. Unless forced it does nothing, and
// returns false, when the set is as new already.
func (s *Store) replace(id, key string, m selMeta, objs []storedObject, force bool) ([]change, bool, error) {
	if have, found, err := s.meta(id, key); err != nil || (found && !force && !m.supersedes(have)) {
		return nil, false, err
	}
	var changes []change
	replaced := false
	err := s.db.Update(func(tx *bolt.Tx) error {
		b, ob, err := createSelBucket(tx, id, key)
		if err != nil {
			return err
		}
		if b.Get(keyMeta) != nil && !force {
			if have, err := readMeta(b); err != nil || !m.supersedes(have) {
				return err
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
	return s.db.Update(func(tx *bolt.Tx) error {
		if selBucket(tx, id, key) == nil {
			return nil
		}
		return tx.Bucket(bucketIDs).Bucket([]byte(id)).DeleteBucket([]byte(key))
	})
}

// pruneGets removes entries of single gets last stored before cutoff.
func (s *Store) pruneGets(cutoff time.Time) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		ids := tx.Bucket(bucketIDs)
		return ids.ForEachBucket(func(id []byte) error {
			idb := ids.Bucket(id)
			var old [][]byte
			err := idb.ForEachBucket(func(k []byte) error {
				m, err := readMeta(idb.Bucket(k))
				if err == nil && m.Selector.Get && m.Stored.Before(cutoff) {
					old = append(old, bytes.Clone(k))
				}
				return err
			})
			for _, k := range old {
				err = errors.Join(err, idb.DeleteBucket(k))
			}
			return err
		})
	})
}
