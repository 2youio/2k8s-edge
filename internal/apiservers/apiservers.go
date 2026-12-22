// Package apiservers finds the cluster's kube-apiservers: each writes its address into the
// EndpointSlice default/kubernetes.
package apiservers

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"time"

	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
)

const name = "kubernetes"

// dialTimeout is for each apiserver: one that is gone must not take the time of the others.
const dialTimeout = 3 * time.Second

// Finder knows the kube-apiservers.
type Finder struct {
	fixed    string // the only one, if not empty
	informer cache.SharedIndexInformer
	own      func() ([]net.Addr, error)
}

// Fixed knows only the apiserver at addr, a host:port.
func Fixed(addr string) *Finder { return &Finder{fixed: addr} }

// Watch watches the EndpointSlice until ctx ends.
func Watch(ctx context.Context, client kubernetes.Interface) *Finder {
	f := informers.NewSharedInformerFactoryWithOptions(client, 0, informers.WithNamespace(metav1.NamespaceDefault),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.FieldSelector = fields.OneTermEqualSelector(metav1.ObjectNameField, name).String()
		}))
	inf := f.Discovery().V1().EndpointSlices().Informer()
	f.Start(ctx.Done())
	return &Finder{informer: inf, own: net.InterfaceAddrs}
}

// Synced reports whether the EndpointSlice has been looked for, where it is needed.
func (f *Finder) Synced() bool { return f.fixed != "" || f.informer.HasSynced() }

// Dial connects to a kube-apiserver: this host's own if it has one that answers.
func (f *Finder) Dial(ctx context.Context) (net.Conn, error) {
	if !f.Synced() && !cache.WaitForCacheSync(ctx.Done(), f.Synced) {
		return nil, errors.New("the EndpointSlice default/kubernetes has not been read yet")
	}
	errs := []error{errors.New("no kube-apiserver answers, of those in the EndpointSlice default/kubernetes or --apiserver")}
	d := net.Dialer{Timeout: dialTimeout}
	for _, addr := range f.addresses() {
		c, err := d.DialContext(ctx, "tcp", addr)
		if err == nil {
			return c, nil
		}
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}

// addresses returns the apiservers' as host:port, this host's own first and the others in any order.
func (f *Finder) addresses() []string {
	if f.fixed != "" {
		return []string{f.fixed}
	}
	o, ok, _ := f.informer.GetIndexer().GetByKey(metav1.NamespaceDefault + "/" + name)
	if !ok {
		return nil
	}
	slice := o.(*discoveryv1.EndpointSlice)
	port := slices.IndexFunc(slice.Ports, func(p discoveryv1.EndpointPort) bool { return ptr.Deref(p.Name, "") == "https" && p.Port != nil })
	if port < 0 {
		return nil
	}
	own := map[netip.Addr]bool{}
	addrs, _ := f.own() // without them any apiserver will do
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			own[p.Addr().Unmap()] = true
		}
	}
	var mine, others []string
	for _, e := range slice.Endpoints {
		if !ptr.Deref(e.Conditions.Ready, true) {
			continue
		}
		for _, host := range e.Addresses {
			addr := net.JoinHostPort(host, fmt.Sprint(*slice.Ports[port].Port))
			if ip, err := netip.ParseAddr(host); err == nil && own[ip.Unmap()] {
				mine = append(mine, addr)
			} else {
				others = append(others, addr)
			}
		}
	}
	rand.Shuffle(len(others), func(i, j int) { others[i], others[j] = others[j], others[i] })
	return append(mine, others...)
}
