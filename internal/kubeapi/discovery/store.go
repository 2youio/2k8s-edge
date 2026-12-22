package discovery

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"slices"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
)

// The store's buckets: per identity the records of its documents, and the bodies
// by their hash, once for all identities that were given the same one.
var (
	bucketRecords = []byte("discovery")
	bucketBodies  = []byte("discovery-bodies")
)

// maxVariants bounds the Accept headers a path is stored for, per identity.
const maxVariants = 8

// record describes the apiserver's last answer to an identity for a path and Accept.
type record struct {
	Path         string `json:"path"`
	Accept       string `json:"accept,omitempty"`
	ContentType  string `json:"contentType"`
	ETag         string `json:"etag,omitempty"`
	LastModified string `json:"lastModified,omitempty"`
	Vary         string `json:"vary,omitempty"`
	CacheControl string `json:"cacheControl,omitempty"`
	Body         string `json:"body"`    // the body's SHA-256
	Size         int64  `json:"size"`    // of the body, not compressed
	Fetched      int64  `json:"fetched"` // Unix nanoseconds
}

func (r record) key() []byte { return []byte(r.Path + "\x00" + r.Accept) }

func (r record) stored() bool { return r.Body != "" }

// same reports whether o is the same answer.
func (r record) same(o record) bool {
	o.Fetched = r.Fetched
	return r == o
}

// document is an answer with its body, compressed; nil when that is only stored.
type document struct {
	record
	gz []byte
}

type store struct{ *cache.Store }

// readRecord decodes a record; one of another version's format counts as absent.
func readRecord(v []byte) (record, bool) {
	var r record
	return r, v != nil && json.Unmarshal(v, &r) == nil
}

func identity(tx *bolt.Tx, id cache.Identity) *bolt.Bucket {
	if b := tx.Bucket(bucketRecords); b != nil {
		return b.Bucket([]byte(id))
	}
	return nil
}

// seen is when an identity was last there; its bucket's sequence number, which has no
// other use here, keeps it.
func seen(b *bolt.Bucket) time.Time { return time.Unix(int64(b.Sequence()), 0) }

func setSeen(b *bolt.Bucket, t time.Time) error { return b.SetSequence(uint64(t.Unix())) }

// recordsIn lists the records of an identity's bucket by path, those of one path
// only unless it is "".
func recordsIn(b *bolt.Bucket, path string) (out []record) {
	var prefix []byte
	if path != "" {
		prefix = record{Path: path}.key()
	}
	c := b.Cursor()
	for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
		if r, ok := readRecord(v); ok {
			out = append(out, r)
		}
	}
	return out
}

func (s store) records(id cache.Identity, path string) (out []record, err error) {
	err = s.View(func(tx *bolt.Tx) error {
		if b := identity(tx, id); b != nil {
			out = recordsIn(b, path)
		}
		return nil
	})
	return out, err
}

// get returns id's record for a path and Accept, and the newest one of any
// identity that has an ETag.
func (s store) get(id cache.Identity, path, accept string) (own, newest record, err error) {
	key := record{Path: path, Accept: accept}.key()
	err = s.View(func(tx *bolt.Tx) error {
		all := tx.Bucket(bucketRecords)
		if all == nil {
			return nil
		}
		return all.ForEachBucket(func(k []byte) error {
			r, ok := readRecord(all.Bucket(k).Get(key))
			if !ok {
				return nil
			}
			if string(k) == string(id) {
				own = r
			}
			if r.ETag != "" && r.Fetched > newest.Fetched {
				newest = r
			}
			return nil
		})
	})
	return own, newest, err
}

// body returns a stored body, compressed, nil if there is none.
func (s store) body(hash string) (gz []byte, err error) {
	err = s.View(func(tx *bolt.Tx) error {
		if b := tx.Bucket(bucketBodies); b != nil {
			gz = bytes.Clone(b.Get([]byte(hash)))
		}
		return nil
	})
	return gz, err
}

// identities lists who has documents.
func (s store) identities() (out []cache.Identity, err error) {
	err = s.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketRecords)
		if b == nil {
			return nil
		}
		return b.ForEachBucket(func(k []byte) error {
			out = append(out, cache.Identity(k))
			return nil
		})
	})
	return out, err
}

var errNoBody = errors.New("the body is no longer stored")

// put stores d for id, seen at now, in place of the path's oldest variant if there are too many.
func (s store) put(id cache.Identity, d document, now time.Time) error {
	v, err := json.Marshal(d.record)
	if err != nil {
		return err
	}
	return s.Update(func(tx *bolt.Tx) error {
		bodies, err := tx.CreateBucketIfNotExists(bucketBodies)
		if err != nil {
			return err
		}
		if bodies.Get([]byte(d.Body)) == nil {
			if d.gz == nil {
				return errNoBody
			}
			if err := bodies.Put([]byte(d.Body), d.gz); err != nil {
				return err
			}
		}
		all, err := tx.CreateBucketIfNotExists(bucketRecords)
		if err != nil {
			return err
		}
		b, err := all.CreateBucketIfNotExists([]byte(id))
		if err != nil {
			return err
		}
		others := slices.DeleteFunc(recordsIn(b, d.Path), func(r record) bool { return r.Accept == d.Accept })
		if len(others) >= maxVariants {
			oldest := slices.MinFunc(others, func(a, b record) int { return cmp.Compare(a.Fetched, b.Fetched) })
			if err := b.Delete(oldest.key()); err != nil {
				return err
			}
		}
		if err := setSeen(b, now); err != nil {
			return err
		}
		return b.Put(d.key(), v)
	})
}

// drop forgets id's document.
func (s store) drop(id cache.Identity, r record) error {
	return s.Update(func(tx *bolt.Tx) error {
		if b := identity(tx, id); b != nil {
			return b.Delete(r.key())
		}
		return nil
	})
}

// touch records that id is still there at now, at most once every margin.
func (s store) touch(id cache.Identity, now time.Time, margin time.Duration) error {
	stale := false
	if err := s.View(func(tx *bolt.Tx) error {
		b := identity(tx, id)
		stale = b != nil && now.Sub(seen(b)) > margin
		return nil
	}); err != nil || !stale {
		return err
	}
	return s.Update(func(tx *bolt.Tx) error {
		if b := identity(tx, id); b != nil {
			return setSeen(b, now)
		}
		return nil
	})
}

// prune drops the identities not seen since cutoff, and the bodies no one has any more.
func (s store) prune(cutoff time.Time) error {
	garbage := false
	if err := s.View(func(tx *bolt.Tx) error {
		ids, bodies := unused(tx, cutoff)
		garbage = len(ids)+len(bodies) > 0
		return nil
	}); err != nil || !garbage {
		return err
	}
	return s.Update(func(tx *bolt.Tx) error {
		ids, bodies := unused(tx, cutoff)
		for _, id := range ids {
			if err := tx.Bucket(bucketRecords).DeleteBucket(id); err != nil {
				return err
			}
		}
		for _, k := range bodies {
			if err := tx.Bucket(bucketBodies).Delete(k); err != nil {
				return err
			}
		}
		return nil
	})
}

// unused lists the keys of what prune drops: identities gone or without documents, and bodies.
func unused(tx *bolt.Tx, cutoff time.Time) (ids, bodies [][]byte) {
	all, stored := tx.Bucket(bucketRecords), tx.Bucket(bucketBodies)
	if all == nil || stored == nil {
		return nil, nil
	}
	used := map[string]bool{}
	_ = all.ForEachBucket(func(id []byte) error {
		b := all.Bucket(id)
		if k, _ := b.Cursor().First(); k == nil || seen(b).Before(cutoff) {
			ids = append(ids, bytes.Clone(id))
			return nil
		}
		for _, r := range recordsIn(b, "") {
			used[r.Body] = true
		}
		return nil
	})
	_ = stored.ForEach(func(k, _ []byte) error {
		if !used[string(k)] {
			bodies = append(bodies, bytes.Clone(k))
		}
		return nil
	})
	return ids, bodies
}
