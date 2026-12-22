package cache

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	bolt "go.etcd.io/bbolt"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
)

var (
	bucketTokens  = []byte("tokens")
	bucketIDs     = []byte("ids")
	bucketObjects = []byte("o")
	bucketRVs     = []byte("v")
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
}

func (m selMeta) gvk() schema.GroupVersionKind {
	return schema.FromAPIVersionAndKind(m.APIVersion, m.Kind)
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

// selBucket returns the selection's bucket, creating it when create is set.
func selBucket(tx *bolt.Tx, id, key string, create bool) (*bolt.Bucket, error) {
	ids := tx.Bucket(bucketIDs)
	if !create {
		idb := ids.Bucket([]byte(id))
		if idb == nil {
			return nil, nil
		}
		return idb.Bucket([]byte(key)), nil
	}
	idb, err := ids.CreateBucketIfNotExists([]byte(id))
	if err != nil {
		return nil, err
	}
	return idb.CreateBucketIfNotExists([]byte(key))
}

func readMeta(b *bolt.Bucket) (selMeta, error) {
	var m selMeta
	v := b.Get(keyMeta)
	if v == nil {
		return m, fmt.Errorf("selection without meta")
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
		b, _ := selBucket(tx, id, key, false)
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
		b, _ := selBucket(tx, id, key, false)
		if b == nil {
			return nil
		}
		ob, rb := b.Bucket(bucketObjects), b.Bucket(bucketRVs)
		if ob == nil {
			return nil
		}
		return ob.ForEach(func(k, v []byte) error {
			out = append(out, storedObject{Key: string(k), RV: string(rb.Get(k)), Data: bytes.Clone(v)})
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
		b, _ := selBucket(tx, id, key, false)
		if b == nil || b.Bucket(bucketObjects) == nil {
			return nil
		}
		v := b.Bucket(bucketObjects).Get([]byte(objKey))
		if v == nil {
			return nil
		}
		found = true
		o = storedObject{Key: objKey, RV: string(b.Bucket(bucketRVs).Get([]byte(objKey))), Data: bytes.Clone(v)}
		return nil
	})
	return o, found, err
}

// replace makes objs the selection's whole set in one transaction and returns
// the differences to the set it held.
func (s *Store) replace(id, key string, m selMeta, objs []storedObject) ([]change, error) {
	var changes []change
	err := s.db.Update(func(tx *bolt.Tx) error {
		changes = nil
		b, err := selBucket(tx, id, key, true)
		if err != nil {
			return err
		}
		old := map[string]storedObject{}
		if ob, rb := b.Bucket(bucketObjects), b.Bucket(bucketRVs); ob != nil {
			err := ob.ForEach(func(k, v []byte) error {
				old[string(k)] = storedObject{Key: string(k), RV: string(rb.Get(k)), Data: bytes.Clone(v)}
				return nil
			})
			if err != nil {
				return err
			}
			if err := b.DeleteBucket(bucketObjects); err != nil {
				return err
			}
			if err := b.DeleteBucket(bucketRVs); err != nil {
				return err
			}
		}
		ob, err := b.CreateBucket(bucketObjects)
		if err != nil {
			return err
		}
		rb, err := b.CreateBucket(bucketRVs)
		if err != nil {
			return err
		}
		for _, o := range objs {
			if err := ob.Put([]byte(o.Key), o.Data); err != nil {
				return err
			}
			if err := rb.Put([]byte(o.Key), []byte(o.RV)); err != nil {
				return err
			}
			prev, had := old[o.Key]
			delete(old, o.Key)
			switch {
			case !had:
				changes = append(changes, change{Type: watch.Added, Obj: o})
			case prev.RV != o.RV:
				changes = append(changes, change{Type: watch.Modified, Obj: o})
			}
		}
		for _, o := range old {
			changes = append(changes, change{Type: watch.Deleted, Obj: o})
		}
		return writeMeta(b, m)
	})
	return changes, err
}

// apply stores one watch event and the selection's new meta.
func (s *Store) apply(id, key string, m selMeta, typ watch.EventType, o storedObject) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b, err := selBucket(tx, id, key, true)
		if err != nil {
			return err
		}
		ob, err := b.CreateBucketIfNotExists(bucketObjects)
		if err != nil {
			return err
		}
		rb, err := b.CreateBucketIfNotExists(bucketRVs)
		if err != nil {
			return err
		}
		switch typ {
		case watch.Added, watch.Modified:
			if err := ob.Put([]byte(o.Key), o.Data); err != nil {
				return err
			}
			if err := rb.Put([]byte(o.Key), []byte(o.RV)); err != nil {
				return err
			}
		case watch.Deleted:
			if err := ob.Delete([]byte(o.Key)); err != nil {
				return err
			}
			if err := rb.Delete([]byte(o.Key)); err != nil {
				return err
			}
		}
		return writeMeta(b, m)
	})
}

// setMeta updates a stored selection's meta, as on a bookmark.
func (s *Store) setMeta(id, key string, m selMeta) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b, err := selBucket(tx, id, key, false)
		if err != nil || b == nil {
			return err
		}
		return writeMeta(b, m)
	})
}

// drop removes a selection, as when its object is gone.
func (s *Store) drop(id, key string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		idb := tx.Bucket(bucketIDs).Bucket([]byte(id))
		if idb == nil || idb.Bucket([]byte(key)) == nil {
			return nil
		}
		return idb.DeleteBucket([]byte(key))
	})
}
