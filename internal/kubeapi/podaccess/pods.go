package podaccess

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"

	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// podWait is how long a pod's address may be news: the apiserver has it before the watch here.
const podWait = 2 * time.Second

// byIP indexes the pods that have an address of their own.
const byIP = "ip"

// Pods opens the core's connections to the pods of this node, and to nothing else.
type Pods struct {
	pods cache.Indexer
	// Refused counts what is asked for and is no pod of this node.
	Refused prometheus.Counter
}

// NewPods returns Pods that knows none until Watch runs.
func NewPods() *Pods {
	return &Pods{
		pods: cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{byIP: func(o any) ([]string, error) { return podIPs(o.(*corev1.Pod)), nil }}),
		Refused: prometheus.NewCounter(prometheus.CounterOpts{Name: "edge_kube_api_pod_streams_refused_total",
			Help: "Connections of the core that were not for a pod of this node."}),
	}
}

// podIPs are the addresses that are the pod's alone, as long as it has them.
func podIPs(p *corev1.Pod) (ips []string) {
	if p.Spec.HostNetwork || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
		return nil
	}
	for _, ip := range p.Status.PodIPs {
		ips = append(ips, ip.IP)
	}
	return ips
}

// Watch keeps the pods of the node named node current until ctx ends. c is a core/v1 client.
func (p *Pods) Watch(ctx context.Context, c cache.Getter, node string) {
	lw := cache.NewListWatchFromClient(c, "pods", metav1.NamespaceAll, fields.OneTermEqualSelector("spec.nodeName", node))
	r := cache.NewReflectorWithOptions(lw, &corev1.Pod{}, p.pods, cache.ReflectorOptions{Name: "pods of this node"})
	wait.UntilWithContext(ctx, func(ctx context.Context) { _ = r.ListAndWatchWithContext(ctx) }, time.Second)
}

// Serve is the tunnel's handler of streams to pods.
func (p *Pods) Serve(h tunnel.Header, st net.Conn) {
	c, err := tunnel.Relay(context.Background(), st, func(ctx context.Context) (net.Conn, error) {
		if err := p.check(ctx, h.Addr); err != nil {
			p.Refused.Inc()
			return nil, err
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", h.Addr)
	})
	if err == nil {
		h.Splice()(st, c, tunnel.Uncounted{}, tunnel.Uncounted{})
	}
}

// check allows only the address of a pod: neither the host's own, which are in the podCIDR too, nor
// those that nobody has, which would lead to the site's network.
func (p *Pods) check(ctx context.Context, addr string) error {
	to, err := netip.ParseAddrPort(addr)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, podWait)
	defer cancel()
	if wait.PollUntilContextCancel(ctx, 50*time.Millisecond, true, func(context.Context) (bool, error) {
		found, err := p.pods.ByIndex(byIP, to.Addr().String())
		return len(found) > 0, err
	}) != nil {
		return fmt.Errorf("no pod of this node has the address %s", to.Addr())
	}
	own, err := net.InterfaceAddrs()
	if err != nil {
		return err
	}
	if slices.ContainsFunc(own, func(a net.Addr) bool { return hostAddr(a) == to.Addr() }) {
		return fmt.Errorf("%s is an address of the host", to.Addr())
	}
	return nil
}
