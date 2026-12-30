// Package nodes holds what the 2k8s-hub controllers and the node agent share about Nodes.
package nodes

import (
	"cmp"
	"context"
	"encoding/json"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

// Scheme returns a scheme with the core and the 2k8s-edge types.
func Scheme() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(edgev1.AddToScheme(s))
	return s
}

// Tunnels tells whether a node's tunnel is up on any hub: the hub's tunnel registry knows.
type Tunnels interface {
	HasTunnel(node string) bool
}

// EdgeSelector selects the 2k8s-edge nodes.
var EdgeSelector = client.MatchingLabels{edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge}

// IsEdge reports whether a node is a 2k8s-edge node.
func IsEdge(n *corev1.Node) bool {
	return n.Labels[edgev1.LabelEdgeAgent] == edgev1.EdgeAgent2k8sEdge
}

// PodCIDRPending reports whether a node waits for 2k8s-hub to see to its podCIDR.
func PodCIDRPending(n *corev1.Node) bool {
	return slices.ContainsFunc(n.Spec.Taints, IsPodCIDRPending)
}

// IsPodCIDRPending reports whether a taint is that of PodCIDRPending.
func IsPodCIDRPending(t corev1.Taint) bool { return t.Key == edgev1.TaintPodCIDRPending }

// KubeletAddress returns the address by which the core dials an edge node's kubelet: the first
// InternalIP. A node writes its addresses itself; the others do not count, so that one that lies
// can claim the address of one other node at a time. Without one it is the zero Addr.
func KubeletAddress(n *corev1.Node) netip.Addr {
	if !IsEdge(n) {
		return netip.Addr{}
	}
	ip, _ := netip.ParseAddr(InternalIP(n)) // else the zero Addr
	return PlainAddr(ip)
}

// PlainAddr is the one form of an address in which two of them are compared.
func PlainAddr(ip netip.Addr) netip.Addr { return ip.Unmap().WithZone("") }

// KubeletAddressKeys are a node's keys in an index by KubeletAddress.
func KubeletAddressKeys(n *corev1.Node) []string {
	if ip := KubeletAddress(n); ip.IsValid() {
		return []string{ip.String()}
	}
	return nil
}

// Names lists names for a message, sorted, and only the first of many.
func Names(names []string) string {
	const most = 5
	names = slices.Sorted(slices.Values(names))
	if len(names) > most { // not how many: a condition would change with each
		return strings.Join(names[:most], ", ") + " and others"
	}
	return strings.Join(names, ", ")
}

// InternalIP returns a Node's first InternalIP, "" if it has none.
func InternalIP(n *corev1.Node) string {
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			return a.Address
		}
	}
	return ""
}

// DefaultKubeletPort is that of a kubelet whose config has none.
const DefaultKubeletPort = 10250

// KubeletPort returns the port of a Node's kubelet.
func KubeletPort(n *corev1.Node) int {
	return cmp.Or(int(n.Status.DaemonEndpoints.KubeletEndpoint.Port), DefaultKubeletPort)
}

// IsKubeEdge reports whether KubeEdge's kubelet was the last to report the node's status.
func IsKubeEdge(n *corev1.Node) bool {
	return strings.Contains(n.Status.NodeInfo.KubeletVersion, "-kubeedge-")
}

// HasEdgeRole reports whether a node has the role of edge nodes of every kind.
func HasEdgeRole(n *corev1.Node) bool {
	_, ok := n.Labels[edgev1.LabelEdgeRole]
	return ok
}

// IsAnyEdge reports whether a node is an edge node of any kind.
func IsAnyEdge(n *corev1.Node) bool {
	return HasEdgeRole(n) || IsEdge(n) || IsKubeEdge(n)
}

// NotEdgeSelector selects the nodes that are not IsAnyEdge, as far as labels tell.
var NotEdgeSelector = func() client.MatchingLabelsSelector {
	s, err := labels.Parse("!" + edgev1.LabelEdgeRole + "," + edgev1.LabelEdgeAgent + "!=" + edgev1.EdgeAgent2k8sEdge)
	utilruntime.Must(err)
	return client.MatchingLabelsSelector{Selector: s}
}()

// Condition returns a node condition, or nil.
func Condition(n *corev1.Node, t corev1.NodeConditionType) *corev1.NodeCondition {
	for i := range n.Status.Conditions {
		if n.Status.Conditions[i].Type == t {
			return &n.Status.Conditions[i]
		}
	}
	return nil
}

// SetCondition gives n a condition, whose times are set to now, and reports whether anything but the
// times is new. A transition is a change of the status only.
func SetCondition(n *corev1.Node, want corev1.NodeCondition, now metav1.Time) (changed bool) {
	want.LastHeartbeatTime, want.LastTransitionTime = now, now
	c := Condition(n, want.Type)
	switch {
	case c == nil:
		n.Status.Conditions = append(n.Status.Conditions, want)
		return true
	case c.Status == want.Status && c.Reason == want.Reason && c.Message == want.Message:
		return false
	case c.Status == want.Status:
		want.LastTransitionTime = c.LastTransitionTime
	}
	*c = want
	return true
}

// IsReady reports whether a node's Ready condition is True.
func IsReady(n *corev1.Node) bool {
	c := Condition(n, corev1.NodeReady)
	return c != nil && c.Status == corev1.ConditionTrue
}

// Older reports whether a was created before b; the name decides between equals.
func Older(a, b metav1.Object) bool {
	ta, tb := a.GetCreationTimestamp(), b.GetCreationTimestamp()
	if !ta.Equal(&tb) {
		return ta.Before(&tb)
	}
	return a.GetName() < b.GetName()
}

// Encode returns the JSON form of an annotation value.
func Encode(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only plain structs are encoded
	}
	return string(b)
}

// SetLabel sets or, for an empty value, removes a label.
func SetLabel(n *corev1.Node, key, value string) {
	if value == "" {
		delete(n.Labels, key)
		return
	}
	metav1.SetMetaDataLabel(&n.ObjectMeta, key, value)
}

// SetZone gives a node of a site the zone of the same name, by which endpoints are filtered, and takes it
// off again when the node has left the site. A zone that somebody else gave a node in no site stays.
func SetZone(n *corev1.Node) {
	site, ours := n.Labels[edgev1.LabelSite], n.Annotations[edgev1.AnnotationZone]
	switch zone := n.Labels[corev1.LabelTopologyZone]; {
	case site != "" && zone != site:
		SetLabel(n, corev1.LabelTopologyZone, site)
		ours = site
	case site != "" && ours != "":
		ours = site
	case site == "":
		if ours != "" && zone == ours {
			SetLabel(n, corev1.LabelTopologyZone, "")
		}
		ours = ""
	}
	SetAnnotation(n, edgev1.AnnotationZone, ours)
}

// Patch writes the change of an object since from, unless someone else changed it meanwhile:
// a merge patch replaces whole lists, such as taints.
func Patch(ctx context.Context, c client.Client, to, from client.Object) error {
	return c.Patch(ctx, to, client.MergeFromWithOptions(from, client.MergeFromWithOptimisticLock{}))
}

// SetAnnotation sets or, for an empty value, removes an annotation.
func SetAnnotation(o client.Object, key, value string) {
	a := o.GetAnnotations()
	if value == "" {
		if _, ok := a[key]; ok {
			delete(a, key)
			o.SetAnnotations(a) // an unstructured object has given a copy
		}
		return
	}
	if a == nil {
		a = map[string]string{}
	}
	a[key] = value
	o.SetAnnotations(a)
}
