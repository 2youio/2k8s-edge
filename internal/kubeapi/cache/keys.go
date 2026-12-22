package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/2youio/2k8s-edge/internal/kubeapi/satoken"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// keyRetryMin is the least time between two reads of the cluster's keys.
const keyRetryMin = 10 * time.Second

// keyring holds the public keys of the cluster's ServiceAccount tokens, to check offline
// those the apiserver was never asked about.
type keyring struct {
	mu   sync.Mutex
	keys *satoken.Keys // nil until read once
	// audiences are the apiserver's own; nil until learned: the issuer is one by default.
	audiences []string
	missing   string // the ID of an accepted token's key that is not in keys
	wake      chan struct{}
}

// Names of the records in bucketState.
const (
	stateKeys      = "serviceaccount-keys"
	stateAudiences = "apiserver-audiences"
)

func (c *Cache) loadKeys() error {
	c.keys.wake = make(chan struct{}, 1)
	return errors.Join(c.cfg.Store.record(bucketState, stateKeys, &c.keys.keys),
		c.cfg.Store.record(bucketState, stateAudiences, &c.keys.audiences))
}

// keepKeys reads the cluster's keys every Config.KeyRefresh, and as soon as the apiserver
// accepts a token signed with one that is not known: a rotation.
func (c *Cache) keepKeys(ctx context.Context) {
	backoff := tunnel.Backoff{Min: keyRetryMin, Max: c.cfg.KeyRefresh}
	var logged string
	for {
		delay := wait.Jitter(c.cfg.KeyRefresh, 0.2)
		err := c.readKeys(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			backoff.Reset()
			logged = ""
		} else {
			if kind := errorKind(err); kind != logged {
				c.cfg.Logf("cache: reading the keys of ServiceAccount tokens: %v", err)
				logged = kind
			}
			if c.offline() { // a try costs nothing
				backoff.Reset()
			}
			delay = backoff.Next()
		}
		next := time.After(delay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(keyRetryMin):
		}
		select {
		case <-ctx.Done():
			return
		case <-next:
		case <-c.keys.wake:
		}
	}
}

// readKeys reads the keys, as the node, and stores them if they changed. It is an error if
// the key it was read for is not there yet, as while the apiservers restart one by one.
func (c *Cache) readKeys(ctx context.Context) error {
	config, err := c.document(ctx, satoken.ConfigPath)
	if err != nil {
		return err
	}
	set, err := c.document(ctx, satoken.KeysPath)
	if err != nil {
		return err
	}
	keys, err := satoken.Parse(config, set)
	if err != nil {
		return err
	}
	k := &c.keys
	k.mu.Lock()
	defer k.mu.Unlock()
	if !reflect.DeepEqual(k.keys, keys) {
		if err := c.cfg.Store.putRecord(bucketState, stateKeys, keys); err != nil {
			return err
		}
		k.keys = keys
	}
	if k.missing != "" && !keys.Has(k.missing) {
		return errors.New("an accepted token's key is not among them")
	}
	k.missing = ""
	return nil
}

// document gets a non-resource path as the node.
func (c *Cache) document(ctx context.Context, path string) ([]byte, error) {
	// No Accept header: the keys have a media type of their own.
	resp, err := c.get(ctx, &client{standing: accepted}, path, nil, http.Header{}, true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %w", path, statusError(resp))
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

// noteKey has the keys read again if a token the apiserver issued or accepted for id is
// signed with none of them.
func (c *Cache) noteKey(id Identity, token string) {
	if !id.serviceAccount() {
		return
	}
	kid, err := satoken.KeyID(token)
	k := &c.keys
	k.mu.Lock()
	defer k.mu.Unlock()
	if err != nil || k.keys == nil || k.keys.Has(kid) || k.missing == kid { // missing: being tried
		return
	}
	k.missing = kid
	select {
	case k.wake <- struct{}{}:
	default:
	}
}

// noteAudiences learns the apiserver's own audiences.
func (c *Cache) noteAudiences(audiences []string) {
	k := &c.keys
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(audiences) == 0 || slices.Equal(k.audiences, audiences) {
		return
	}
	if err := c.cfg.Store.putRecord(bucketState, stateAudiences, audiences); err != nil {
		c.cfg.Logf("cache: storing the apiserver's audiences: %v", err)
		return // the next answer has them again
	}
	k.audiences = audiences
}

// node is the name of the node whose kubelet id is, if it is one's.
func (id Identity) node() (name string, ok bool) { return strings.CutPrefix(string(id), nodePrefix) }

func (id Identity) serviceAccount() bool {
	return strings.HasPrefix(string(id), serviceAccountPrefix)
}

// Answers to tokens that are no good.
var (
	errExpired = apierrors.NewUnauthorized("the token has expired")
	errRefused = apierrors.NewUnauthorized("the apiserver has refused the token")
)

// vouch returns nil if the cache may answer cl while the apiserver cannot be asked, else the
// error to answer: 401 for a token that is no good, 503 for one that cannot be judged here.
func (c *Cache) vouch(cl *client) error {
	switch {
	case cl.expired(c.now()):
		return errExpired
	case cl.standing == refused:
		return errRefused
	case cl.standing != unjudged:
		return nil
	case !cl.id.serviceAccount():
		return c.unavailable()
	}
	c.keys.mu.Lock()
	keys, audiences := c.keys.keys, c.keys.audiences
	c.keys.mu.Unlock()
	if keys == nil {
		return c.unavailable()
	}
	if len(audiences) == 0 {
		audiences = []string{keys.Issuer}
	}
	err := keys.Verify(cl.token, string(cl.id), audiences, c.now())
	switch {
	case errors.Is(err, satoken.ErrUnknownKey):
		return c.unavailable()
	case err != nil:
		return apierrors.NewUnauthorized("the token is not valid: " + err.Error())
	}
	// Not accepted: only the apiserver can tell whether its pod still exists.
	cl.standing = vouched
	c.remember(cl)
	return nil
}

// refusal answers a request that only the apiserver could, when it is out of reach.
func (c *Cache) refusal(cl *client) error {
	if cl.expired(c.now()) {
		return errExpired
	}
	return c.unavailable()
}
