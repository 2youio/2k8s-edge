package podaccess

import (
	"net"
	"net/netip"
	"os"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
)

const (
	// factsTTL is how long facts are taken as read; those that are not complete are read again
	// after factsRetry.
	factsTTL   = time.Minute
	factsRetry = time.Second
)

// facts are what a node must know of its cluster to serve its pods. Any may be missing.
type facts struct {
	serviceIPs []net.IP       // of kubernetes.default
	podCIDRs   []netip.Prefix // of the node; it may have none
	nodeRead   bool           // and does not wait for a podCIDR
	domain     string         // the cluster's
	configRead bool           // whether domain is what the kubelet has, if only that it has none
}

// source reads the facts from what the kubelet has had from the cache, so that they are there offline.
type source struct {
	stored        Stored
	node          func() (string, error)
	kubeletConfig string // its file

	mu   sync.Mutex
	last facts
	next time.Time
}

// get returns the facts; what cannot be read now is as it was last.
func (s *source) get() facts {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if now.Before(s.next) {
		return s.last
	}
	s.read()
	s.next = now.Add(factsTTL)
	if len(s.last.serviceIPs) == 0 || !s.last.nodeRead || !s.last.configRead {
		s.next = now.Add(factsRetry)
	}
	return s.last
}

func (s *source) read() {
	if name, err := s.node(); err == nil {
		s.readObjects(name)
	}
	if b, err := os.ReadFile(s.kubeletConfig); err == nil {
		var c struct {
			ClusterDomain string `json:"clusterDomain"`
		}
		if yaml.Unmarshal(b, &c) == nil {
			s.last.domain, s.last.configRead = c.ClusterDomain, true
		}
	}
}

// readObjects reads what is stored for the kubelet of the node name.
func (s *source) readObjects(name string) {
	id := cache.Identity(edgev1.NodeUserPrefix + name)
	stored := func(resource, namespace, name string) runtime.Object {
		obj, _ := s.stored(id, corev1.SchemeGroupVersion.WithResource(resource), namespace, name)
		return obj
	}
	if svc, ok := stored("services", metav1.NamespaceDefault, service).(*corev1.Service); ok {
		s.last.serviceIPs = nil
		for _, c := range svc.Spec.ClusterIPs {
			if ip := net.ParseIP(c); ip != nil {
				s.last.serviceIPs = append(s.last.serviceIPs, ip)
			}
		}
	}
	if n, ok := stored("nodes", "", name).(*corev1.Node); ok {
		s.last.podCIDRs = nil
		s.last.nodeRead = len(n.Spec.PodCIDRs) > 0 || !slices.ContainsFunc(n.Spec.Taints, func(t corev1.Taint) bool { return t.Key == edgev1.TaintPodCIDRPending })
		for _, c := range n.Spec.PodCIDRs {
			if p, err := netip.ParsePrefix(c); err == nil {
				s.last.podCIDRs = append(s.last.podCIDRs, p)
			}
		}
	}
}
