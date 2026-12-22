package hub

import (
	"context"
	"errors"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

// NodeWatch knows every Node's age, edge label, InternalIP and kubelet port. It is apart from the
// controllers' cache, which only the leading hub has.
type NodeWatch struct {
	informer cache.SharedIndexInformer
	lister   corelisters.NodeLister
}

// WatchNodes watches the Nodes until ctx ends.
func WatchNodes(ctx context.Context, client kubernetes.Interface) *NodeWatch {
	f := informers.NewSharedInformerFactoryWithOptions(client, 0, informers.WithTransform(slim))
	inf := f.Core().V1().Nodes()
	w := &NodeWatch{informer: inf.Informer(), lister: inf.Lister()}
	f.Start(ctx.Done())
	return w
}

// slim keeps what NodeWatch needs of a Node.
func slim(o any) (any, error) {
	n, ok := o.(*corev1.Node)
	if !ok {
		return o, nil
	}
	out := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n.Name, UID: n.UID, ResourceVersion: n.ResourceVersion, CreationTimestamp: n.CreationTimestamp}}
	if v, ok := n.Labels[edgev1.LabelEdgeAgent]; ok {
		out.Labels = map[string]string{edgev1.LabelEdgeAgent: v}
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
	if !w.Synced() && !cache.WaitForCacheSync(ctx.Done(), w.informer.HasSynced) {
		return nil, errors.New("2k8s-hub has not read the Nodes yet")
	}
	n, err := w.lister.Get(name)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return n, err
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
	_, err := w.lister.Get(name)
	return err == nil
}

func internalIP(n *corev1.Node) string {
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			return a.Address
		}
	}
	return ""
}
