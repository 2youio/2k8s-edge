// Package podaccess leads the pods of an edge node that use kubernetes.default to 2k8s-kube-api on
// their node: the Service's endpoint there, a listener for pods, and a certificate of the cluster's CA.
package podaccess

import (
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
)

// service is the name of the apiserver's Service, in the default namespace.
const service = "kubernetes"

// View is another View but for kubernetes.default: Endpoint is the only one that clients see of it.
type View struct {
	cache.View                // covers EndpointSlices and Endpoints
	Endpoint   netip.AddrPort // IPv4
}

// Apply implements cache.View.
func (v View) Apply(obj runtime.Object) runtime.Object {
	switch o := obj.(type) {
	case *discoveryv1.EndpointSlice:
		if o.Namespace == metav1.NamespaceDefault && o.Labels[discoveryv1.LabelServiceName] == service && o.AddressType == discoveryv1.AddressTypeIPv4 {
			return v.slice(o)
		}
	case *corev1.Endpoints:
		if o.Namespace == metav1.NamespaceDefault && o.Name == service && !hasIPv6(o) {
			return v.endpoints(o)
		}
	}
	return v.View.Apply(obj)
}

func hasIPv6(e *corev1.Endpoints) bool {
	return slices.ContainsFunc(e.Subsets, func(s corev1.EndpointSubset) bool {
		return slices.ContainsFunc(s.Addresses, func(a corev1.EndpointAddress) bool { return strings.Contains(a.IP, ":") })
	})
}

func (v View) slice(s *discoveryv1.EndpointSlice) *discoveryv1.EndpointSlice {
	out := *s
	out.Endpoints = []discoveryv1.Endpoint{{Addresses: []string{v.Endpoint.Addr().String()},
		Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}}}
	out.Ports = nil
	for _, p := range s.Ports {
		p.Port = ptr.To(int32(v.Endpoint.Port()))
		out.Ports = append(out.Ports, p)
	}
	return &out
}

func (v View) endpoints(e *corev1.Endpoints) *corev1.Endpoints {
	out := *e
	out.Subsets = nil
	if len(e.Subsets) > 0 {
		subset := corev1.EndpointSubset{Addresses: []corev1.EndpointAddress{{IP: v.Endpoint.Addr().String()}}}
		for _, p := range e.Subsets[0].Ports {
			p.Port = int32(v.Endpoint.Port())
			subset.Ports = append(subset.Ports, p)
		}
		out.Subsets = []corev1.EndpointSubset{subset}
	}
	return &out
}
