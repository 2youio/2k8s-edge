package hub

import (
	"cmp"
	"context"
	"net"
	"slices"
	"strconv"
	"time"

	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
)

// WatchPeers calls set with the ready endpoints of the headless Service
// namespace/service, as peers on port, whenever they change, until ctx ends.
func WatchPeers(ctx context.Context, client kubernetes.Interface, namespace, service string, port int, set func([]Peer)) error {
	sel := labels.Set{discoveryv1.LabelServiceName: service}.String()
	f := informers.NewSharedInformerFactoryWithOptions(client, 10*time.Minute,
		informers.WithNamespace(namespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = sel }))
	inf := f.Discovery().V1().EndpointSlices()
	lister := inf.Lister()
	var last []Peer
	update := func() {
		ss, err := lister.EndpointSlices(namespace).List(labels.Everything())
		if err != nil {
			return
		}
		peers := PeersFromSlices(ss, port)
		if !slices.Equal(peers, last) {
			last = peers
			set(peers)
		}
	}
	// Handlers run on one goroutine per informer, so update needs no lock.
	_, err := inf.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { update() },
		UpdateFunc: func(any, any) { update() },
		DeleteFunc: func(any) { update() },
	})
	if err != nil {
		return err
	}
	f.Start(ctx.Done())
	<-ctx.Done()
	f.Shutdown()
	return nil
}

// PeersFromSlices lists the ready endpoints of slices, by node name.
// Terminating ones count too: a draining hub still holds tunnels.
func PeersFromSlices(eps []*discoveryv1.EndpointSlice, port int) []Peer {
	var out []Peer
	for _, s := range eps {
		for _, e := range s.Endpoints {
			up := ptr.Deref(e.Conditions.Ready, true) || ptr.Deref(e.Conditions.Terminating, false)
			if up && len(e.Addresses) > 0 && ptr.Deref(e.NodeName, "") != "" {
				out = append(out, Peer{Name: *e.NodeName, Addr: net.JoinHostPort(e.Addresses[0], strconv.Itoa(port))})
			}
		}
	}
	slices.SortFunc(out, func(a, b Peer) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Addr, b.Addr)) })
	return slices.Compact(out)
}
