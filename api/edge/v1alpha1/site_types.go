package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// DefaultNodeCIDRMaskSize is the prefix length of a node's podCIDR when a Site gives none.
const DefaultNodeCIDRMaskSize int32 = 26

// DefaultPodCIDRMaskSize is the prefix length of a range that 2k8s-hub chooses when nothing says another.
const DefaultPodCIDRMaskSize int32 = 20

// Site condition types.
const (
	// SiteReady is True when a node that joins the site now gets all that 2k8s-hub has to give.
	SiteReady = "Ready"
	// SiteIPPoolReady is True when the site's Calico IPPool is as it should be. Only with pools: calico
	// in the ConfigMap SiteSettingsName.
	SiteIPPoolReady = "IPPoolReady"
	// SiteRangeFull is True when the Site's pod CIDR range has no free block.
	SiteRangeFull = "PodCIDRRangeFull"
	// SiteRangeConflict is True when the range overlaps another Site's or a reserved range.
	SiteRangeConflict = "PodCIDRRangeConflict"
)

// Reasons of SiteReady and SiteIPPoolReady.
const (
	ReasonReady = "Ready"
	// ReasonDeleting: the Site waits for its nodes or its pool.
	ReasonDeleting = "Deleting"
	// ReasonOverlap: something else has addresses of the range.
	ReasonOverlap = "Overlap"
	// ReasonOutsideRange: the range is not in that of all sites.
	ReasonOutsideRange = "OutsideRange"
	// ReasonNoFreeRange: no range of the wanted length is left.
	ReasonNoFreeRange = "NoFreeRange"
	// ReasonNoRange: the Site has no podCIDR, and nothing says where to choose one.
	ReasonNoRange = "NoRange"
	// ReasonNoFreeBlock: no podCIDR is left in the range.
	ReasonNoFreeBlock = "NoFreeBlock"
	// ReasonInvalidBlockSize: Calico does not take nodeCIDRMaskSize as a blockSize.
	ReasonInvalidBlockSize = "InvalidBlockSize"
	// ReasonPoolDiffers: an IPPool of somebody has the range or the name, and other fields.
	ReasonPoolDiffers = "PoolDiffers"
	// ReasonInvalidSettings: the ConfigMap SiteSettingsName cannot be read.
	ReasonInvalidSettings = "InvalidSettings"
	// ReasonNotAllowed: 2k8s-hub lacks the rights of deploy/calico, or Calico is not there.
	ReasonNotAllowed = "NotAllowed"
)

// SiteSpec holds the settings of a site. Node labels override them per node.
// +kubebuilder:validation:XValidation:rule="!has(self.podCIDR) || cidr(self.podCIDR).prefixLength() <= (has(self.nodeCIDRMaskSize) ? self.nodeCIDRMaskSize : 26)",message="nodeCIDRMaskSize must not be shorter than the podCIDR prefix"
type SiteSpec struct {
	// AutonomySeconds is how long pods on the site's nodes tolerate a lost tunnel. Without it
	// there is no limit.
	// +kubebuilder:validation:Minimum=0
	// +optional
	AutonomySeconds *int64 `json:"autonomySeconds,omitempty"`

	// SiteLocal turns filtering of endpoints to the site's nodes on or off. Without it, it is on.
	// +optional
	SiteLocal *bool `json:"siteLocal,omitempty"`

	// PodCIDR is the IPv4 range of the site's pods. If 2k8s-hub makes Calico IPPools, it is that of the
	// site's pool, and 2k8s-hub chooses a free one when it is unset. Else the site's nodes get their
	// podCIDRs from it, unless 2k8s-hub runs with --pod-cidrs=none.
	// +kubebuilder:validation:MaxLength=18
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).ip().family() == 4",message="podCIDR must be an IPv4 CIDR"
	// +kubebuilder:validation:XValidation:rule="!isCIDR(self) || cidr(self) == cidr(self).masked()",message="podCIDR must have no host bits set"
	// +optional
	PodCIDR string `json:"podCIDR,omitempty"`

	// PodCIDRMaskSize is the prefix length of the range that 2k8s-hub chooses when podCIDR is unset;
	// that of the ConfigMap site-settings when unset, or 20.
	// +kubebuilder:validation:Minimum=8
	// +kubebuilder:validation:Maximum=30
	// +optional
	PodCIDRMaskSize *int32 `json:"podCIDRMaskSize,omitempty"`

	// NodeCIDRMaskSize is the prefix length of what a node gets of the range at a time: its podCIDR, or
	// the blockSize of the site's IPPool. When unset, 26, and for a pool that of the ConfigMap site-settings.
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
	// PodCIDR is the range of the site's IPPool, given or chosen. It does not change.
	// +kubebuilder:validation:MaxLength=18
	// +optional
	PodCIDR string `json:"podCIDR,omitempty"`
	// NodeCIDRMaskSize is the blockSize of the site's IPPool. It does not change.
	// +optional
	NodeCIDRMaskSize *int32 `json:"nodeCIDRMaskSize,omitempty"`
	// IPPool is the name of the site's Calico IPPool.
	// +optional
	IPPool string `json:"ipPool,omitempty"`
	// PodCIDRAllocations lists the podCIDRs given to the site's nodes.
	// +listType=map
	// +listMapKey=node
	// +optional
	PodCIDRAllocations []PodCIDRAllocation `json:"podCIDRAllocations,omitempty"`
	// PodCIDRsFree counts the free node blocks left in the site's range.
	// +optional
	PodCIDRsFree *int64 `json:"podCIDRsFree,omitempty"`
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Site is a site of edge nodes: those with its name in the label topology.2you.io/site. Make it before
// they join.
// +genclient
// +genclient:nonNamespaced
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="State",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Nodes",type=integer,JSONPath=`.status.nodes`
// +kubebuilder:printcolumn:name="Ready nodes",type=integer,JSONPath=`.status.readyNodes`
// +kubebuilder:printcolumn:name="Tunnels",type=integer,JSONPath=`.status.connectedTunnels`
// +kubebuilder:printcolumn:name="Autonomy",type=integer,JSONPath=`.spec.autonomySeconds`
// +kubebuilder:printcolumn:name="PodCIDR",type=string,JSONPath=`.spec.podCIDR`
// +kubebuilder:printcolumn:name="Pool range",type=string,JSONPath=`.status.podCIDR`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63",message="a Site is named as a topology.2you.io/site label value: at most 63 characters"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.spec) || !has(oldSelf.spec.podCIDR) || (has(oldSelf.status) && !has(oldSelf.status.podCIDR) && has(oldSelf.status.conditions) && oldSelf.status.conditions.exists(c, c.type == 'IPPoolReady' && c.status == 'False')) || (has(self.spec) && has(self.spec.podCIDR) && self.spec.podCIDR == oldSelf.spec.podCIDR)",message="podCIDR cannot be changed once set, unless the site waits for its IPPool"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.spec) || !has(oldSelf.spec.podCIDR) || (has(oldSelf.status) && !has(oldSelf.status.podCIDR) && has(oldSelf.status.conditions) && oldSelf.status.conditions.exists(c, c.type == 'IPPoolReady' && c.status == 'False')) || (has(self.spec) && has(self.spec.nodeCIDRMaskSize) == has(oldSelf.spec.nodeCIDRMaskSize) && (!has(self.spec.nodeCIDRMaskSize) || self.spec.nodeCIDRMaskSize == oldSelf.spec.nodeCIDRMaskSize))",message="nodeCIDRMaskSize cannot be changed once podCIDR is set, unless the site waits for its IPPool"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.status) || !has(oldSelf.status.podCIDR) || !has(self.spec) || !has(self.spec.podCIDR) || self.spec.podCIDR == oldSelf.status.podCIDR || (has(oldSelf.spec) && has(oldSelf.spec.podCIDR) && self.spec.podCIDR == oldSelf.spec.podCIDR)",messageExpression="'the site has the range ' + oldSelf.status.podCIDR + ', which cannot be changed'"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.status) || !has(oldSelf.status.nodeCIDRMaskSize) || !has(self.spec) || !has(self.spec.nodeCIDRMaskSize) || self.spec.nodeCIDRMaskSize == oldSelf.status.nodeCIDRMaskSize || (has(oldSelf.spec) && has(oldSelf.spec.nodeCIDRMaskSize) && self.spec.nodeCIDRMaskSize == oldSelf.spec.nodeCIDRMaskSize)",message="the site's IPPool has blocks of status.nodeCIDRMaskSize, which cannot be changed"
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
