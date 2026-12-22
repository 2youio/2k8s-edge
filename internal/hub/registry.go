package hub

import (
	"maps"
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

type remoteHub struct {
	gen    uint64
	claims map[string]time.Time
}

// NewRegistry returns an empty registry for the hub named self.
func NewRegistry(self string) *Registry {
	return &Registry{self: self, local: map[string]time.Time{}, remote: map[string]*remoteHub{}}
}

// wins reports whether claim (hubA, a) beats (hubB, b): later connect, then lower hub name.
func wins(hubA string, a time.Time, hubB string, b time.Time) bool {
	if !a.Equal(b) {
		return a.After(b)
	}
	return hubA < hubB
}

// SetLocal records this hub's claim on node.
func (r *Registry) SetLocal(node string, since time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.local[node] = since
}

// DeleteLocal drops this hub's claim on node if it is still the one from since.
func (r *Registry) DeleteLocal(node string, since time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.local[node]; ok && s.Equal(since) {
		delete(r.local, node)
		return true
	}
	return false
}

// LocalClaims returns a copy of this hub's claims.
func (r *Registry) LocalClaims() map[string]time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.local)
}

// SyncRemote replaces hub's claims, starting generation gen of its connection.
func (r *Registry) SyncRemote(hub string, gen uint64, claims map[string]time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := maps.Clone(claims)
	if c == nil {
		c = map[string]time.Time{}
	}
	r.remote[hub] = &remoteHub{gen: gen, claims: c}
}

// ClaimRemote records hub's claim on node, if gen is hub's current connection.
func (r *Registry) ClaimRemote(hub string, gen uint64, node string, since time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	rh := r.remote[hub]
	if rh == nil || rh.gen != gen {
		return false
	}
	rh.claims[node] = since
	return true
}

// ReleaseRemote drops hub's claim on node from since, if gen is current.
func (r *Registry) ReleaseRemote(hub string, gen uint64, node string, since time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	rh := r.remote[hub]
	if rh == nil || rh.gen != gen {
		return false
	}
	if s, ok := rh.claims[node]; ok && s.Equal(since) {
		delete(rh.claims, node)
		return true
	}
	return false
}

// DropRemote forgets hub if gen is its current connection, returning the nodes it held.
func (r *Registry) DropRemote(hub string, gen uint64) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	rh := r.remote[hub]
	if rh == nil || rh.gen != gen {
		return nil
	}
	delete(r.remote, hub)
	return keys(rh.claims)
}

// Holder returns the hub whose claim on node wins.
func (r *Registry) Holder(node string) (hub string, since time.Time, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, held := r.local[node]; held {
		hub, since, ok = r.self, s, true
	}
	for name, rh := range r.remote {
		if s, held := rh.claims[node]; held && (!ok || wins(name, s, hub, since)) {
			hub, since, ok = name, s, true
		}
	}
	return hub, since, ok
}

// Hubs returns this hub and every remote hub with a live connection.
func (r *Registry) Hubs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append(keys(r.remote), r.self)
}

// Conflicts counts nodes claimed by more than one hub.
func (r *Registry) Conflicts() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := map[string]int{}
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

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
