package hub

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
)

const (
	// joinTime is how much older than its Node a certificate may be: a node that joins gets
	// it first. A node that takes longer loses its tunnel, joinMargin earlier.
	joinTime   = 10 * time.Minute
	joinMargin = time.Minute
	// lateNotice: a removal heard of this long after the new Node was made was before it. One
	// heard of sooner may be of a node that made its Node again, so its time stands.
	lateNotice = 2 * time.Second
	// bootstrapLife ends the tunnels of tokens, which a removed node could otherwise keep.
	bootstrapLife = 10 * time.Minute
)

// nodeRemoved closes the tunnel of a node whose Node was deleted, and has the certificates
// refused that it has now. Every hub watches the Nodes and does this for itself.
func (h *Hub) nodeRemoved(node string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.setRemovedLocked(node, time.Now())
}

// nodeMade corrects the time of a removal that was heard of only after the node had joined
// again: its new certificate must not count as an old one.
func (h *Hub) nodeMade(n *corev1.Node, replaced bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	at := h.removed[n.Name]
	if replaced {
		at = time.Now()
	}
	if at.After(n.CreationTimestamp.Add(lateNotice)) {
		at = n.CreationTimestamp.Add(-joinTime)
	}
	if !at.IsZero() {
		h.setRemovedLocked(n.Name, at)
	}
}

func (h *Hub) setRemovedLocked(node string, at time.Time) {
	h.removed[node] = at
	if t := h.byNode[node]; t != nil && h.isRemovedLocked(t.id) {
		go t.close(reasonRemoved)
	}
}

func (h *Hub) isRemovedLocked(id Identity) bool {
	return !id.Bootstrap && id.issued.Before(h.removed[id.Name])
}

// checkNode refuses the certificate of a removed node. For a removal before this hub started
// it goes by the Node: a certificate without one must be new, and from after the start.
func (h *Hub) checkNode(ctx context.Context, id Identity) error {
	if id.Bootstrap || h.cfg.Nodes == nil {
		return nil
	}
	n, err := h.cfg.Nodes.get(ctx, id.Name)
	if err != nil {
		return err
	}
	var oldest time.Time
	if n != nil {
		oldest = n.CreationTimestamp.Add(-joinTime)
	} else if oldest = time.Now().Add(-joinTime); oldest.Before(h.started) {
		oldest = h.started
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.isRemovedLocked(id) || id.issued.Before(oldest) {
		return fmt.Errorf("%w: node %s was removed, or did not finish its join", ErrUnauthenticated, id.Name)
	}
	return nil
}

// limit calls end when id's tunnel must not last longer: a token's, or that of a node which
// does not make its Node in time. No deletion would ever end that one.
func (h *Hub) limit(id Identity, end func()) (stop func() bool) {
	if id.Bootstrap {
		return time.AfterFunc(bootstrapLife, end).Stop
	}
	if h.cfg.Nodes == nil || h.cfg.Nodes.has(id.Name) {
		return func() bool { return false }
	}
	return time.AfterFunc(time.Until(id.issued.Add(joinTime-joinMargin)), func() {
		if !h.cfg.Nodes.has(id.Name) {
			end()
		}
	}).Stop
}
