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

// NodeWatch knows every Node's edge label, InternalIP and kubelet port. It is apart from the
// controllers' cache, which only the leading hub has.
type NodeWatch struct {
	lister corelisters.NodeLister
	synced cache.InformerSynced
}

// WatchNodes watches the Nodes until ctx ends.
func WatchNodes(ctx context.Context, client kubernetes.Interface) *NodeWatch {
	f := informers.NewSharedInformerFactoryWithOptions(client, 0, informers.WithTransform(routingOnly))
	inf := f.Core().V1().Nodes()
	w := &NodeWatch{lister: inf.Lister(), synced: inf.Informer().HasSynced}
	f.Start(ctx.Done())
	return w
}

// routingOnly keeps what NodeWatch needs of a Node.
func routingOnly(o any) (any, error) {
	n, ok := o.(*corev1.Node)
	if !ok {
		return o, nil
	}
	slim := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n.Name, UID: n.UID, ResourceVersion: n.ResourceVersion}}
	if v, ok := n.Labels[edgev1.LabelEdgeAgent]; ok {
		slim.Labels = map[string]string{edgev1.LabelEdgeAgent: v}
	}
	if ip := internalIP(n); ip != "" {
		slim.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}
	}
	slim.Status.DaemonEndpoints = n.Status.DaemonEndpoints
	return slim, nil
}

// get returns the named Node, nil if there is none, waiting for the first list until ctx ends.
func (w *NodeWatch) get(ctx context.Context, name string) (*corev1.Node, error) {
	if !w.synced() && !cache.WaitForCacheSync(ctx.Done(), w.synced) {
		return nil, errors.New("2k8s-hub has not read the Nodes yet")
	}
	n, err := w.lister.Get(name)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return n, err
}

func internalIP(n *corev1.Node) string {
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			return a.Address
		}
	}
	return ""
}
