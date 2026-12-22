package hub

import (
	"context"
	"errors"
	"fmt"
	"net/netip"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// NodeWatch knows every Node's age, edge label, InternalIP and kubelet port. It is apart from the
// controllers' cache, which only the leading hub has.
type NodeWatch struct {
	informer cache.SharedIndexInformer
	// virtual is the range of the virtual node addresses, if there are any.
	virtual netip.Prefix
}

// byVirtualIP indexes the edge nodes by the address that 2k8s-hub gave them.
const byVirtualIP = "virtualIP"

// WatchNodes watches the Nodes until ctx ends. virtual is the range of the virtual node
// addresses; without one no address leads to an edge node.
func WatchNodes(ctx context.Context, client kubernetes.Interface, virtual netip.Prefix) *NodeWatch {
	f := informers.NewSharedInformerFactoryWithOptions(client, 0, informers.WithTransform(slim))
	inf := f.Core().V1().Nodes().Informer()
	utilruntime.Must(inf.AddIndexers(cache.Indexers{byVirtualIP: func(o any) ([]string, error) {
		if n, ok := o.(*corev1.Node); ok {
			return nodes.VirtualIPKeys(n), nil
		}
		return nil, nil
	}})) // fails only when started
	f.Start(ctx.Done())
	return &NodeWatch{informer: inf, virtual: virtual}
}

// slim keeps what NodeWatch needs of a Node.
func slim(o any) (any, error) {
	n, ok := o.(*corev1.Node)
	if !ok {
		return o, nil
	}
	out := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n.Name, UID: n.UID, ResourceVersion: n.ResourceVersion, CreationTimestamp: n.CreationTimestamp}}
	for _, l := range []string{edgev1.LabelEdgeAgent, edgev1.LabelVirtualIP} {
		if v, ok := n.Labels[l]; ok {
			metav1.SetMetaDataLabel(&out.ObjectMeta, l, v)
		}
	}
	if ip := internalIP(n); ip != "" {
		out.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}
	}
	out.Status.DaemonEndpoints = n.Status.DaemonEndpoints
	return out, nil
}

// Synced reports whether the first list is there: no node gets in before.
func (w *NodeWatch) Synced() bool { return w.informer.HasSynced() }

// get returns the named Node, nil if there is none, waiting for the first list until ctx ends.
func (w *NodeWatch) get(ctx context.Context, name string) (*corev1.Node, error) {
	if err := w.wait(ctx); err != nil {
		return nil, err
	}
	return w.lookup(name), nil
}

// lookup returns the named Node, nil if it is not known.
func (w *NodeWatch) lookup(name string) *corev1.Node {
	if o, ok, _ := w.informer.GetIndexer().GetByKey(name); ok {
		return o.(*corev1.Node)
	}
	return nil
}

func (w *NodeWatch) wait(ctx context.Context) error {
	if !w.Synced() && !cache.WaitForCacheSync(ctx.Done(), w.informer.HasSynced) {
		return errors.New("2k8s-hub has not read the Nodes yet")
	}
	return nil
}

// byVirtual returns the edge node with a virtual address, nil if none has it. It does not go
// by the addresses in a Node's status: a node writes those itself.
func (w *NodeWatch) byVirtual(ctx context.Context, ip netip.Addr) (*corev1.Node, error) {
	if err := w.wait(ctx); err != nil {
		return nil, err
	}
	found, err := w.informer.GetIndexer().ByIndex(byVirtualIP, ip.String())
	switch {
	case err != nil || len(found) == 0:
		return nil, err
	case len(found) > 1:
		return nil, fmt.Errorf("%d nodes have the virtual address %s", len(found), ip)
	}
	return found[0].(*corev1.Node), nil
}

// onChange has made called for each new Node, and removed for each that is deleted. One that was
// replaced while the watch was away is only made, with replaced set.
func (w *NodeWatch) onChange(made func(n *corev1.Node, replaced bool), removed func(node string)) {
	_, _ = w.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{ // fails only when stopped
		AddFunc: func(o any) { made(o.(*corev1.Node), false) },
		UpdateFunc: func(before, after any) {
			if b, a := before.(*corev1.Node), after.(*corev1.Node); b.UID != a.UID {
				made(a, true)
			}
		},
		DeleteFunc: func(o any) {
			if name, err := cache.DeletionHandlingMetaNamespaceKeyFunc(o); err == nil {
				removed(name)
			}
		},
	})
}

func (w *NodeWatch) has(name string) bool {
	return w.lookup(name) != nil
}

func internalIP(n *corev1.Node) string {
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			return a.Address
		}
	}
	return ""
}
