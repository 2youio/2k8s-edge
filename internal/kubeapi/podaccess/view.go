// Package podaccess leads the pods of an edge node that use kubernetes.default to 2k8s-kube-api on
// their node: the Service's endpoint there, a listener for pods, and a certificate that only they trust.
package podaccess

import (
	"maps"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
)

const (
	// service is the name of the apiserver's Service, in the default namespace.
	service = "kubernetes"
	// rootCA is the ConfigMap of each namespace that its pods' ca.crt comes from, caKey its key.
	rootCA = "kube-root-ca.crt"
	caKey  = "ca.crt"
)

var configMaps = corev1.SchemeGroupVersion.WithResource("configmaps")

// View implements cache.ByClient over another View: every client sees Endpoint as the only one of
// kubernetes.default, and the kubelet sees CA added to the cluster's in the kube-root-ca.crt ConfigMaps.
type View struct {
	cache.View                // covers EndpointSlices and Endpoints
	Endpoint   netip.AddrPort // IPv4
	CA         string         // in PEM
}

// For implements cache.ByClient.
func (v View) For(id cache.Identity, gvr schema.GroupVersionResource) cache.View {
	if _, kubelet := edgev1.NodeOfUser(string(id)); kubelet && gvr == configMaps {
		return caView{v.CA}
	}
	if v.Covers(gvr) {
		return v
	}
	return nil
}

// Apply implements cache.View for the endpoints.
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

// caView is the kubelet's of ConfigMaps.
type caView struct{ ca string }

// Covers implements cache.View.
func (caView) Covers(gvr schema.GroupVersionResource) bool { return gvr == configMaps }

// Apply implements cache.View.
func (v caView) Apply(obj runtime.Object) runtime.Object {
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok || cm.Name != rootCA || cm.Data[caKey] == "" {
		return obj
	}
	out := *cm
	out.Data = maps.Clone(cm.Data)
	out.Data[caKey] = strings.TrimRight(cm.Data[caKey], "\n") + "\n" + v.ca
	return &out
}

// Same implements cache.View: every write of a ConfigMap is news.
func (caView) Same(_, _ runtime.Object) bool { return false }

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
