package hub

import (
	"maps"
	"slices"
	"sync"
	"time"
)

// Registry is the in-memory tunnel registry (T3): which hub holds which node's
// tunnel and since when. When claims collide, the later connect wins.
type Registry struct {
	self   string
	mu     sync.Mutex
	local  map[string]time.Time
	remote map[string]*remoteHub
}

// remoteHub is one peer connection's claims; stale once the peer has joined again.
type remoteHub struct {
	name   string
	claims map[string]time.Time
}

// NewRegistry returns an empty registry for the hub named self.
func NewRegistry(self string) *Registry {
	return &Registry{self: self, local: map[string]time.Time{}, remote: map[string]*remoteHub{}}
}

// Claim records that this hub holds node, connected now. The claim is stamped
// after every other one known, so hubs' clocks need not agree.
func (r *Registry) Claim(node string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	since := time.Now()
	if _, last, ok := r.holderLocked(node); ok && !since.After(last) {
		since = last.Add(time.Nanosecond)
	}
	r.local[node] = since
}

// Release drops this hub's claim on node.
func (r *Registry) Release(node string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.local, node)
}

// Local returns this hub's claim on node, zero if it has none.
func (r *Registry) Local(node string) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.local[node]
}

// Join starts a connection of peer without claims; it returns the nodes that
// an earlier connection of the peer claimed.
func (r *Registry) Join(peer string) (*remoteHub, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var old []string
	if rh := r.remote[peer]; rh != nil {
		old = slices.Collect(maps.Keys(rh.claims))
	}
	rh := &remoteHub{name: peer, claims: map[string]time.Time{}}
	r.remote[peer] = rh
	return rh, old
}

// SetRemote records the peer's claim on node, or its release if since is zero.
func (r *Registry) SetRemote(rh *remoteHub, node string, since time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if since.IsZero() {
		delete(rh.claims, node)
	} else {
		rh.claims[node] = since
	}
}

// Leave ends a peer connection, returning the nodes it claimed; none if the
// peer has joined again meanwhile.
func (r *Registry) Leave(rh *remoteHub) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.remote[rh.name] != rh {
		return nil
	}
	delete(r.remote, rh.name)
	return slices.Collect(maps.Keys(rh.claims))
}

// Holder returns the hub whose claim on node wins: the later, then the lower-named.
func (r *Registry) Holder(node string) (hub string, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	hub, _, ok = r.holderLocked(node)
	return hub, ok
}

// Held returns the nodes whose winning claim is this hub's.
func (r *Registry) Held() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for node := range r.local {
		if hub, _, _ := r.holderLocked(node); hub == r.self {
			out = append(out, node)
		}
	}
	return out
}

func (r *Registry) holderLocked(node string) (hub string, since time.Time, ok bool) {
	if s, held := r.local[node]; held {
		hub, since, ok = r.self, s, true
	}
	for name, rh := range r.remote {
		s, held := rh.claims[node]
		if held && (!ok || s.After(since) || s.Equal(since) && name < hub) {
			hub, since, ok = name, s, true
		}
	}
	return hub, since, ok
}

// Hubs returns this hub and every connected peer.
func (r *Registry) Hubs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append(slices.Collect(maps.Keys(r.remote)), r.self)
}

// Conflicts counts nodes claimed by more than one hub.
func (r *Registry) Conflicts() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := make(map[string]int, len(r.local))
	for n := range r.local {
		seen[n]++
	}
	for _, rh := range r.remote {
		for n := range rh.claims {
			seen[n]++
		}
	}
	c := 0
	for _, k := range seen {
		if k > 1 {
			c++
		}
	}
	return c
}
