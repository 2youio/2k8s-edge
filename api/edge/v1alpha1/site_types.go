package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// DefaultNodeCIDRMaskSize is the prefix length of a node's podCIDR when a Site gives none.
const DefaultNodeCIDRMaskSize int32 = 26

// Site condition types.
const (
	// SiteRangeFull is True when the Site's pod CIDR range has no free block.
	SiteRangeFull = "PodCIDRRangeFull"
	// SiteRangeConflict is True when the range overlaps another Site's or a reserved range.
	SiteRangeConflict = "PodCIDRRangeConflict"
)

// SiteSpec holds the settings of a site. Node labels override them per node.
// +kubebuilder:validation:XValidation:rule="!has(self.podCIDR) || cidr(self.podCIDR).prefixLength() <= (has(self.nodeCIDRMaskSize) ? self.nodeCIDRMaskSize : 26)",message="nodeCIDRMaskSize must not be shorter than the podCIDR prefix"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.podCIDR) || (has(self.podCIDR) && self.podCIDR == oldSelf.podCIDR)",message="podCIDR cannot be changed once set"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.podCIDR) || (has(self.nodeCIDRMaskSize) == has(oldSelf.nodeCIDRMaskSize) && (!has(self.nodeCIDRMaskSize) || self.nodeCIDRMaskSize == oldSelf.nodeCIDRMaskSize))",message="nodeCIDRMaskSize cannot be changed once podCIDR is set"
type SiteSpec struct {
	// AutonomySeconds is how long pods on the site's nodes tolerate a lost tunnel. Without it
	// there is no limit.
	// +kubebuilder:validation:Minimum=0
	// +optional
	AutonomySeconds *int64 `json:"autonomySeconds,omitempty"`

	// SiteLocal turns filtering of endpoints to the site's nodes on or off. Without it, it is on.
	// +optional
	SiteLocal *bool `json:"siteLocal,omitempty"`

	// PodCIDR is the IPv4 range the site's nodes get their podCIDRs from. It is not used if
	// 2k8s-hub runs with --pod-cidrs=none.
	// +kubebuilder:validation:MaxLength=18
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).ip().family() == 4",message="podCIDR must be an IPv4 CIDR"
	// +kubebuilder:validation:XValidation:rule="!isCIDR(self) || cidr(self) == cidr(self).masked()",message="podCIDR must have no host bits set"
	// +optional
	PodCIDR string `json:"podCIDR,omitempty"`

	// NodeCIDRMaskSize is the prefix length of each node's podCIDR; 26 when unset.
	// +kubebuilder:validation:Minimum=8
	// +kubebuilder:validation:Maximum=30
	// +optional
	NodeCIDRMaskSize *int32 `json:"nodeCIDRMaskSize,omitempty"`
}

// PodCIDRAllocation is a podCIDR given to a node of the site.
type PodCIDRAllocation struct {
	// +kubebuilder:validation:MaxLength=253
	Node string `json:"node"`
	// +kubebuilder:validation:MaxLength=18
	PodCIDR string `json:"podCIDR"`
}

// SiteStatus is the state of a site as 2k8s-hub sees it.
type SiteStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Nodes counts the nodes labelled with the site.
	Nodes int32 `json:"nodes"`
	// ReadyNodes counts those nodes that are Ready.
	ReadyNodes int32 `json:"readyNodes"`
	// ConnectedTunnels counts those nodes whose tunnel is up.
	ConnectedTunnels int32 `json:"connectedTunnels"`
	// PodCIDRAllocations lists the podCIDRs given to the site's nodes.
	// +listType=map
	// +listMapKey=node
	// +optional
	PodCIDRAllocations []PodCIDRAllocation `json:"podCIDRAllocations,omitempty"`
	// PodCIDRsFree counts the free node blocks left in the site's range.
	// +optional
	PodCIDRsFree *int64 `json:"podCIDRsFree,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Site is one value of the node label topology.2you.io/site, with its settings and status.
// +genclient
// +genclient:nonNamespaced
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Nodes",type=integer,JSONPath=`.status.nodes`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyNodes`
// +kubebuilder:printcolumn:name="Tunnels",type=integer,JSONPath=`.status.connectedTunnels`
// +kubebuilder:printcolumn:name="Autonomy",type=integer,JSONPath=`.spec.autonomySeconds`
// +kubebuilder:printcolumn:name="PodCIDR",type=string,JSONPath=`.spec.podCIDR`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63",message="a Site is named as a topology.2you.io/site label value: at most 63 characters"
type Site struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +optional
	Spec SiteSpec `json:"spec,omitempty"`
	// +optional
	Status SiteStatus `json:"status,omitempty"`
}

// SiteList is a list of Sites.
// +kubebuilder:object:root=true
type SiteList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Site `json:"items"`
}

// MaskSize returns the node podCIDR prefix length of the site.
func (s *SiteSpec) MaskSize() int {
	return int(ptr.Deref(s.NodeCIDRMaskSize, DefaultNodeCIDRMaskSize))
}
