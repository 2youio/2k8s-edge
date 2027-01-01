package cache

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"

	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// failure is of a delivery that is tried again.
type failure struct {
	since, next time.Time
	backoff     tunnel.Backoff
	why         string
}

const (
	maxDeliverDelay = time.Minute
	// compareAtOnce bounds the requests that only compare: after an outage there may be one for each pod.
	compareAtOnce = 8
)

var errNoCredential = errors.New("the client that wrote it has not sent a request with a valid token")

// deliverAll delivers what is due: first the writes, in their order, then it compares the rest.
func (l *localWrites) deliverAll(ctx context.Context) {
	var writes, rest []*kept
	l.lock()
	if !l.outage {
		for key, k := range l.kept {
			switch {
			case !k.local() || l.c.now().Before(l.failed[key].next):
			case k.Dirty:
				writes = append(writes, k)
			default:
				rest = append(rest, k)
			}
		}
	}
	l.mu.Unlock()
	slices.SortFunc(writes, func(a, b *kept) int { return cmp.Compare(a.Seq, b.Seq) })
	one := func(k *kept) {
		if ctx.Err() == nil && !l.c.offline() {
			l.noteDelivery(k, l.deliver(ctx, k.key()))
		}
	}
	for _, k := range writes {
		one(k)
	}
	workqueue.ParallelizeUntil(ctx, compareAtOnce, len(rest), func(i int) { one(rest[i]) })
}

// noteDelivery keeps why k waits, if it does.
func (l *localWrites) noteDelivery(k *kept, err error) {
	l.lock()
	defer l.mu.Unlock()
	key := k.key()
	if err == nil {
		delete(l.failed, key)
		return
	}
	if l.outage {
		return
	}
	now := l.c.now()
	f, again := l.failed[key]
	if !again {
		f.since, f.backoff = now, tunnel.Backoff{Min: l.c.cfg.DeliverEvery, Max: maxDeliverDelay}
	}
	if !errors.Is(err, errNoCredential) { // which costs nothing to find out
		f.next = now.Add(f.backoff.Next())
	}
	if f.why != err.Error() && k.Dirty {
		l.c.cfg.Logf("cache: local writes: %s waits: %v", k, err)
	}
	f.why = err.Error()
	l.failed[key] = f
}

// deliver makes the core's object under key like the node's, or sets the node's aside. An error is of a try to be repeated.
func (l *localWrites) deliver(ctx context.Context, key keptKey) error {
	for range 10 {
		l.lock()
		k := l.kept[key]
		if k == nil || !k.local() {
			l.mu.Unlock()
			return nil
		}
		cl := l.credential(k)
		l.mu.Unlock()
		if cl == nil {
			return errNoCredential
		}
		core, err := l.send(ctx, cl, http.MethodGet, k.selector(), nil)
		if err != nil && !missing(k.selector(), err) {
			return err
		}
		done, err := l.step(ctx, cl, k, core)
		if done || err != nil {
			return err
		}
	}
	return errors.New("the object keeps changing")
}

// credential is the one to deliver k with: its writer's, else that of another client that may write such objects, or wants to.
// After a 403 no other is tried: it may be of this writer or this content.
func (l *localWrites) credential(k *kept) *client {
	for _, id := range append(l.mayWrite(k), l.asking[k.Resource]) {
		if cl := l.c.credential(id); cl != nil {
			return cl
		}
	}
	return nil
}

// step does the next thing for k, given the core's object, nil if there is none.
func (l *localWrites) step(ctx context.Context, cl *client, k *kept, core *unstructured.Unstructured) (done bool, err error) {
	rule := l.rules[k.Resource]
	switch {
	case core == nil:
		if err := l.noteGone(k, k.CoreUID, true); err != nil {
			return false, err
		}
		switch {
		case k.Object == nil, !k.Dirty && rule.Owned.CreatedHere:
			return true, l.settle(k, nil)
		case k.created():
			return l.sendCreate(ctx, cl, k)
		}
		return true, l.giveUp(k, "it is gone on the core", nil)
	case core.GetUID() != k.CoreUID:
		if k.CoreUID != "" && (k.Object == nil || k.created()) { // deleted here
			if err := l.noteGone(k, k.CoreUID, true); err != nil {
				return false, err
			}
		}
		switch {
		case k.Sent != "":
			return false, l.adopt(k, core)
		case k.Object == nil:
			return true, l.settle(k, nil)
		case k.created() && sameContent(k.Object, core):
			return true, l.settle(k, core)
		case k.created():
			return true, l.giveUp(k, "the core has another object of that name", core)
		}
		return true, l.giveUp(k, "it was replaced by another object on the core", core)
	case !l.owns(rule, core):
		return true, l.giveUp(k, "it is no longer this node's on the core", core)
	case k.Object == nil || k.created(): // what the core has goes first
		answer, err := l.sent(ctx, cl, http.MethodDelete, k.selector(), &metav1.DeleteOptions{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "DeleteOptions"}, Preconditions: &metav1.Preconditions{UID: ptr.To(core.GetUID()), ResourceVersion: ptr.To(core.GetResourceVersion())}})
		if err == nil {
			_, gone := deletion(answer)
			err = l.noteGone(k, core.GetUID(), gone)
		}
		if err == nil && k.Object == nil {
			return true, l.settle(k, nil)
		}
		return false, unlessChanged(k, err)
	case !k.Dirty && core.GetResourceVersion() == k.CoreRV, sameContent(k.Object, core):
		return true, l.settle(k, core)
	}
	obj := bare(k.Object)
	obj.SetUID(core.GetUID())
	obj.SetResourceVersion(core.GetResourceVersion())
	return l.sendObject(ctx, cl, http.MethodPut, k, obj)
}

// sendCreate creates k on the core. That it is about to is stored before: the answer may be lost.
func (l *localWrites) sendCreate(ctx context.Context, cl *client, k *kept) (done bool, err error) {
	before := k.Sent != "" // which may still arrive
	sent, err := l.amend(k, func(n *kept) { n.CoreUID, n.CoreRV, n.Sent = "", "", k.Object.GetUID() })
	if err != nil || sent == nil {
		return false, err
	}
	done, err = l.sendObject(ctx, cl, http.MethodPost, sent, bare(k.Object))
	if !done && !before && (err == nil || isStatus(err) && statusObject(err).Code/100 == 4) { // nothing was created
		err = errors.Join(err, l.change(sent, func(now kept, _ bool) error { // also if it was written meanwhile
			if now.Sent != sent.Sent {
				return nil
			}
			now.Sent = ""
			return l.put(&now, true)
		}))
	}
	return done, err
}

func (l *localWrites) sendObject(ctx context.Context, cl *client, method string, k *kept, obj *unstructured.Unstructured) (done bool, err error) {
	now, err := l.send(ctx, cl, method, k.selector(), obj)
	switch {
	case err == nil:
		return true, l.settle(k, now)
	case apierrors.IsBadRequest(err), apierrors.IsInvalid(err), apierrors.IsRequestEntityTooLargeError(err):
		why := "the apiserver refused it: " + err.Error()
		err = l.change(k, func(now kept, same bool) error {
			if done = same; !same { // the newer content may be good
				return nil
			}
			return l.setAside(&now, SetAside{Why: why, IfLost: l.rules[k.Resource].IfLost})
		})
		return done, err
	}
	return false, unlessChanged(k, err)
}

// unlessChanged is nil if err only says that the core's object changed.
func unlessChanged(k *kept, err error) error {
	if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) || missing(k.selector(), err) {
		return nil
	}
	return err
}

// change runs do with a copy of what is kept now in place of k, if anything is, and whether k was not written since.
func (l *localWrites) change(k *kept, do func(now kept, same bool) error) error {
	l.lock()
	defer l.mu.Unlock()
	now := l.kept[k.key()]
	if now == nil {
		return nil
	}
	return do(*now, now.Seq == k.Seq)
}

// amend stores a change of k, unless k was written since, and returns it, else nil.
func (l *localWrites) amend(k *kept, how func(*kept)) (amended *kept, err error) {
	err = l.change(k, func(now kept, same bool) error {
		if !same {
			return nil
		}
		how(&now)
		amended = &now
		return l.put(&now, true)
	})
	return amended, err
}

// adopt takes core for the object that k was sent as.
func (l *localWrites) adopt(k *kept, core *unstructured.Unstructured) error {
	return l.change(k, func(now kept, _ bool) error {
		now.replaces(core, k.Sent)
		return l.put(&now, true)
	})
}

// replaces makes core the object that k is to replace. An object with the UID sent is that one.
func (k *kept) replaces(core *unstructured.Unstructured, sent types.UID) {
	k.CoreUID, k.CoreRV, k.Sent = core.GetUID(), core.GetResourceVersion(), ""
	if k.Object != nil && k.Object.GetUID() == sent {
		obj := k.Object.DeepCopy()
		obj.SetUID(core.GetUID())
		k.hold(obj)
	}
}

// noteGone notes for all identities that the core's object of k with uid is deleted, and maybe gone.
func (l *localWrites) noteGone(k *kept, uid types.UID, gone bool) error {
	return l.forAll(func(id string) error {
		_, err := l.c.noteGone(id, k.selector(), uid, gone)
		return err
	})
}

// dropMarks is for all identities that the core has an object of k's name.
func (l *localWrites) dropMarks(k *kept) error {
	return l.forAll(func(id string) error { return l.c.cfg.Store.dropMark(id, k.selector()) })
}

// forAll calls do with each identity that has anything stored.
func (l *localWrites) forAll(do func(id string) error) error {
	ids, err := l.c.cfg.Store.identities()
	for _, id := range ids {
		err = errors.Join(err, do(id))
	}
	return err
}

// settle notes that the core has k now, as core, or not at all if that is nil. If k was written
// meanwhile, that is to be delivered yet.
func (l *localWrites) settle(k *kept, core *unstructured.Unstructured) error {
	if core != nil {
		if err := l.dropMarks(k); err != nil {
			return err
		}
	}
	return l.change(k, func(now kept, same bool) error {
		switch {
		case same && (core == nil || !l.owned(l.rules[k.Resource], core)):
			return l.drop(&now, core == nil)
		case same && !now.Dirty && core.GetResourceVersion() == now.CoreRV: // on disk it is so already
			now.unverified = l.outage
			l.set(now.key(), &now, true)
			return nil
		case same:
			now.take(core)
		case core != nil:
			now.replaces(core, k.Object.GetUID())
		case now.Object == nil:
			return l.drop(&now, true)
		default:
			now.CoreUID, now.CoreRV, now.Sent = "", "", ""
		}
		return l.put(&now, true)
	})
}

// giveUp sets the present version of k aside, and goes on with the core's if that is the node's.
func (l *localWrites) giveUp(k *kept, why string, core *unstructured.Unstructured) error {
	if core != nil {
		if err := l.dropMarks(k); err != nil {
			return err
		}
	}
	return l.change(k, func(now kept, _ bool) error {
		rule := l.rules[k.Resource]
		if err := l.setAside(&now, SetAside{Why: why, IfLost: rule.IfLost}); err != nil {
			return err
		}
		if core == nil || rule.Owned.CreatedHere || !l.owned(rule, core) {
			return nil
		}
		n := &kept{Resource: k.Resource, Namespace: k.Namespace, Name: k.Name, Writer: now.Writer}
		n.take(core)
		return l.put(n, true)
	})
}

// bare is u without what the apiserver gives an object. Only its metadata may be changed.
func bare(u *unstructured.Unstructured) *unstructured.Unstructured {
	out := maps.Clone(u.Object)
	if m, ok := out["metadata"].(map[string]any); ok {
		m = maps.Clone(m)
		for _, f := range []string{"uid", "resourceVersion", "creationTimestamp", "generation", "managedFields", "selfLink"} {
			delete(m, f)
		}
		out["metadata"] = m
	}
	return &unstructured.Unstructured{Object: out}
}

func sameContent(a, b *unstructured.Unstructured) bool {
	return equality.Semantic.DeepEqual(bare(a).Object, bare(b).Object)
}

// send is sent for an answer that is the object.
func (l *localWrites) send(ctx context.Context, cl *client, method string, sel selector, body any) (*unstructured.Unstructured, error) {
	obj, err := l.sent(ctx, cl, method, sel, body)
	if err != nil {
		return nil, err
	}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok || u.GetUID() == "" {
		return nil, errors.New("the apiserver's answer is not the object")
	}
	return u, nil
}

// sent sends a request of sel's object with cl's credentials, and returns the answer.
func (l *localWrites) sent(ctx context.Context, cl *client, method string, sel selector, body any) (runtime.Object, error) {
	h := http.Header{"Accept": {mediaJSON}}
	var r io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		h.Set("Content-Type", mediaJSON)
		r = bytes.NewReader(data)
	}
	if method == http.MethodPost {
		sel.Name = ""
	}
	resp, err := l.c.do(ctx, cl, method, sel.path(), nil, h, r, true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, l.c.answeredError(cl, resp)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errOffline{err}
	}
	return decode(data)
}
