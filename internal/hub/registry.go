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
	self  string
	mu    sync.Mutex
	hubs  map[string]*hubClaims // this hub's and every connected peer's
	local map[string]time.Time  // this hub's claims, those in hubs[self]
}

// hubClaims is one hub's claims, a peer's for one connection: stale once the peer
// has joined again.
type hubClaims struct {
	name   string
	claims map[string]time.Time
}

// NewRegistry returns an empty registry for the hub named self.
func NewRegistry(self string) *Registry {
	own := &hubClaims{name: self, claims: map[string]time.Time{}}
	return &Registry{self: self, hubs: map[string]*hubClaims{self: own}, local: own.claims}
}

// Claim records that this hub holds node, connected now. The claim is stamped
// after every other one known, so hubs' clocks need not agree.
func (r *Registry) Claim(node string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	since := time.Now().Round(0) // the wall time, which is what peers compare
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
func (r *Registry) Join(peer string) (*hubClaims, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var old []string
	if hc := r.hubs[peer]; hc != nil {
		old = slices.Collect(maps.Keys(hc.claims))
	}
	hc := &hubClaims{name: peer, claims: map[string]time.Time{}}
	r.hubs[peer] = hc
	return hc, old
}

// SetRemote records the peer's claim on node, or its release if since is zero.
func (r *Registry) SetRemote(hc *hubClaims, node string, since time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if since.IsZero() {
		delete(hc.claims, node)
	} else {
		hc.claims[node] = since
	}
}

// Leave ends a peer connection, returning the nodes it claimed; none if the
// peer has joined again meanwhile.
func (r *Registry) Leave(hc *hubClaims) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hubs[hc.name] != hc {
		return nil
	}
	delete(r.hubs, hc.name)
	return slices.Collect(maps.Keys(hc.claims))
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
	out := make([]string, 0, len(r.local))
	for node := range r.local {
		if hub, _, _ := r.holderLocked(node); hub == r.self {
			out = append(out, node)
		}
	}
	return out
}

func (r *Registry) holderLocked(node string) (hub string, since time.Time, ok bool) {
	for name, hc := range r.hubs {
		s, held := hc.claims[node]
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
	return slices.Collect(maps.Keys(r.hubs))
}

// Conflicts counts nodes claimed by more than one hub.
func (r *Registry) Conflicts() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	claims, conflicts := make(map[string]int, len(r.local)), 0
	for _, hc := range r.hubs {
		for n := range hc.claims {
			if claims[n]++; claims[n] == 2 {
				conflicts++
			}
		}
	}
	return conflicts
}
