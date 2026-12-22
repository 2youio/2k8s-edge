package hub

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// NodeWatch knows every Node's age, edge label, InternalIP, kubelet port and podCIDRs. It is apart from the
// controllers' cache, which only the leading hub has.
type NodeWatch struct {
	client   kubernetes.Interface
	informer cache.SharedIndexInformer
	// hub is the Node that catchUp writes to: this hub's own.
	hub string

	mu   sync.Mutex
	next *round     // of catchUp, not begun yet
	turn sync.Mutex // held by the round that runs
	last time.Time  // when that began
}

// byAddress indexes the edge nodes by nodes.KubeletAddress.
const byAddress = "address"

// WatchNodes watches the Nodes until ctx ends, for the hub on the Node named hub.
func WatchNodes(ctx context.Context, client kubernetes.Interface, hub string) *NodeWatch {
	f := informers.NewSharedInformerFactoryWithOptions(client, 0, informers.WithTransform(slim))
	inf := f.Core().V1().Nodes().Informer()
	utilruntime.Must(inf.AddIndexers(cache.Indexers{byAddress: func(o any) ([]string, error) {
		if n, ok := o.(*corev1.Node); ok {
			return nodes.KubeletAddressKeys(n), nil
		}
		return nil, nil
	}})) // fails only when started
	f.Start(ctx.Done())
	return &NodeWatch{client: client, informer: inf, hub: hub}
}

// slim keeps what NodeWatch needs of a Node.
func slim(o any) (any, error) {
	n, ok := o.(*corev1.Node)
	if !ok {
		return o, nil
	}
	out := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n.Name, UID: n.UID, ResourceVersion: n.ResourceVersion, CreationTimestamp: n.CreationTimestamp}}
	if v, ok := n.Labels[edgev1.LabelEdgeAgent]; ok {
		metav1.SetMetaDataLabel(&out.ObjectMeta, edgev1.LabelEdgeAgent, v)
	}
	if v, ok := n.Annotations[annotationSeen]; ok {
		metav1.SetMetaDataAnnotation(&out.ObjectMeta, annotationSeen, v)
	}
	if ip := nodes.InternalIP(n); ip != "" {
		out.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}
	}
	out.Status.DaemonEndpoints = n.Status.DaemonEndpoints
	out.Spec.PodCIDRs = n.Spec.PodCIDRs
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

// at returns the edge node whose kubelet has an address, nil if none has it. Two that say they
// have it are both refused: one of them may lie to get the other's connections.
func (w *NodeWatch) at(ip netip.Addr) (*corev1.Node, error) {
	found, err := w.informer.GetIndexer().ByIndex(byAddress, ip.String())
	if err != nil || len(found) == 0 {
		return nil, err
	}
	if len(found) > 1 {
		var names []string
		for _, o := range found {
			names = append(names, o.(*corev1.Node).Name)
		}
		return nil, &connectError{result: resultShared, msg: fmt.Sprintf("%s is the InternalIP of more than one edge node, none of which can be reached: %s", ip, nodes.Names(names))}
	}
	return found[0].(*corev1.Node), nil
}

// onAddress has got called for each edge node that has got an address, once at finds it there.
func (w *NodeWatch) onAddress(got func(node string, ip netip.Addr)) {
	tell := func(o any) {
		if n := o.(*corev1.Node); nodes.KubeletAddress(n).IsValid() {
			got(n.Name, nodes.KubeletAddress(n))
		}
	}
	_, _ = w.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{ // fails only when stopped
		AddFunc: tell,
		UpdateFunc: func(before, after any) {
			if nodes.KubeletAddress(before.(*corev1.Node)) != nodes.KubeletAddress(after.(*corev1.Node)) {
				tell(after)
			}
		},
	})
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
