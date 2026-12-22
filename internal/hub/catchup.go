package hub

import (
	"context"
	"errors"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// annotationSeen is on the hubs' own Nodes: what catchUp writes last.
const annotationSeen = "edge.2you.io/hub-nodes-seen"

const (
	catchUpTimeout = 5 * time.Second
	catchUpPoll    = 5 * time.Millisecond
	// catchUpGap is the least time between two writes, each of which goes to all who watch the Nodes.
	catchUpGap = 100 * time.Millisecond
)

// round is one write of catchUp, for all that wait for it.
type round struct {
	done chan struct{}
	err  error // once done
}

// catchUp returns once w has every change of a Node that was made before the call. The apiserver
// may know of a node's new address before the watch does, and another node may claim it already.
// Watch events come in the order of the writes, so w waits for one of its own.
func (w *NodeWatch) catchUp(ctx context.Context) error {
	w.mu.Lock()
	r := w.next
	if r == nil {
		r = &round{done: make(chan struct{})}
		w.next = r
		go w.run(r)
	}
	w.mu.Unlock()
	select {
	case <-r.done:
		return r.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// run does r after the round before it. Callers that come once it writes wait for the next one.
func (w *NodeWatch) run(r *round) {
	defer close(r.done)
	w.turn.Lock()
	defer w.turn.Unlock()
	time.Sleep(time.Until(w.last.Add(catchUpGap)))
	w.last = time.Now()
	w.mu.Lock()
	w.next = nil
	w.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), catchUpTimeout)
	defer cancel()
	if err := w.seeOwnWrite(ctx); err != nil {
		r.err = fmt.Errorf("2k8s-hub cannot tell whether it knows the nodes' addresses of now: %w", err)
	}
}

func (w *NodeWatch) seeOwnWrite(ctx context.Context) error {
	mark := time.Now().UTC().Format(time.RFC3339Nano)
	patch := nodes.Encode(map[string]any{"metadata": map[string]any{"annotations": map[string]string{annotationSeen: mark}}})
	if _, err := w.client.CoreV1().Nodes().Patch(ctx, w.hub, types.MergePatchType, []byte(patch), metav1.PatchOptions{}); err != nil {
		return err
	}
	if wait.PollUntilContextCancel(ctx, catchUpPoll, true, func(context.Context) (bool, error) {
		n := w.lookup(w.hub)
		return n != nil && n.Annotations[annotationSeen] == mark, nil
	}) != nil {
		return errors.New("the watch of the Nodes is behind")
	}
	return nil
}
