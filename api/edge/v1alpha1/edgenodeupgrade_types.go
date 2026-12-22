package v1alpha1

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// EdgeNodeUpgrade condition types.
const (
	// UpgradeInvalid is True when the upgrade was refused before any node: bad groups or a conflict.
	UpgradeInvalid = "Invalid"
	// UpgradeComplete is True when no node is left to start or in progress; pending nodes may remain.
	UpgradeComplete = "Complete"
)

// Reasons of the Complete and Invalid conditions.
const (
	ReasonSucceeded       = "Succeeded"
	ReasonNodesFailed     = "NodesFailed"
	ReasonNodesPending    = "NodesPending"
	ReasonStopped         = "Stopped"
	ReasonInProgress      = "InProgress"
	ReasonInvalidSelector = "InvalidSelector"
	ReasonDuplicate       = "DuplicateSelector"
	ReasonConflict        = "Conflict"
)

// Defaults of EdgeNodeUpgradeSpec.
const (
	DefaultDrainTimeout = 10 * time.Minute
	DefaultNodeTimeout  = 20 * time.Minute
)

// Versions names the edge software of a build.
type Versions struct {
	// Kubelet is the kubelet version.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._+-]*$`
	Kubelet string `json:"kubelet"`
	// KubeAPI is the 2k8s-kube-api version.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._+-]*$`
	KubeAPI string `json:"kubeApi"`
}

// UpgradeGroup is a group of nodes, upgraded in parallel with the other groups.
type UpgradeGroup struct {
	// Selector is a label selector in kubectl syntax, such as `inventory.2you.io/country_code in (NL,DE)`.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	Selector string `json:"selector"`
	// Concurrency is how many nodes of the group are upgraded at a time; 1 when unset.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Concurrency *int32 `json:"concurrency,omitempty"`
}

// EdgeNodeUpgradeSpec is the upgrade asked for. Only the timeouts and stop may change, stop
// only to true.
// +kubebuilder:validation:XValidation:rule="has(self.groups) == has(oldSelf.groups) && has(self.nodes) == has(oldSelf.nodes)",message="groups and nodes cannot be changed"
// +kubebuilder:validation:XValidation:rule="!(has(oldSelf.stop) && oldSelf.stop) || (has(self.stop) && self.stop)",message="stop cannot be undone"
type EdgeNodeUpgradeSpec struct {
	// Build is the 2k8s build; nodes get it as the label 2you.io/version when upgraded.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="build is immutable"
	Build string `json:"build"`

	// Versions are the target versions of the build.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="versions are immutable"
	Versions Versions `json:"versions"`

	// Groups are upgraded in parallel; a node is in the first group that selects it,
	// and nodes no group selects form a last group.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="groups are immutable"
	// +optional
	Groups []UpgradeGroup `json:"groups,omitempty"`

	// Nodes, when set, are the only nodes upgraded; empty means every 2k8s-edge node.
	// +listType=set
	// +kubebuilder:validation:MaxItems=20000
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="nodes are immutable"
	// +optional
	Nodes []string `json:"nodes,omitempty"`

	// DrainTimeout limits the drain of each node; 10m when unset.
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('0s')",message="drainTimeout must be a duration such as 10m or 1h30m"
	// +optional
	DrainTimeout *metav1.Duration `json:"drainTimeout,omitempty"`

	// NodeTimeout limits the wait for a node to report the target versions and be Ready; 20m when unset.
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('0s')",message="nodeTimeout must be a duration such as 10m or 1h30m"
	// +optional
	NodeTimeout *metav1.Duration `json:"nodeTimeout,omitempty"`

	// Stop, once true, starts no further node; nodes in progress end as usual.
	// +optional
	Stop bool `json:"stop,omitempty"`
}

// NodeFailure is a node that was not upgraded, with the reason.
type NodeFailure struct {
	// +kubebuilder:validation:MaxLength=253
	Node string `json:"node"`
	// +kubebuilder:validation:MaxLength=1024
	Reason string `json:"reason"`
}

// GroupStatus counts the nodes of one group. The last group of unselected nodes has an empty selector.
type GroupStatus struct {
	Selector string `json:"selector"`
	Nodes    int32  `json:"nodes"`
	Upgraded int32  `json:"upgraded"`
	// StoppedBy names the node whose failure stopped the group.
	// +optional
	StoppedBy string `json:"stoppedBy,omitempty"`
}

// EdgeNodeUpgradeStatus holds counts and failures, not a row per node.
type EdgeNodeUpgradeStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// Nodes counts the nodes the upgrade covers.
	// +optional
	Nodes int32 `json:"nodes,omitempty"`
	// Upgraded counts the nodes that run the target versions under this upgrade's build.
	// +optional
	Upgraded int32 `json:"upgraded,omitempty"`
	// InProgress counts the nodes being upgraded now.
	// +optional
	InProgress int32 `json:"inProgress,omitempty"`
	// Pending lists the nodes skipped because they have no tunnel.
	// +listType=atomic
	// +optional
	Pending []string `json:"pending,omitempty"`
	// Failed lists the nodes that failed or were not upgraded, with the reason. It is atomic
	// as managedFields would double its size: it can hold every node.
	// +listType=atomic
	// +optional
	Failed []NodeFailure `json:"failed,omitempty"`
	// +optional
	Groups []GroupStatus `json:"groups,omitempty"`
}

// EdgeNodeUpgrade upgrades the kubelet and 2k8s-kube-api of 2k8s-edge nodes, group by group.
// +genclient
// +genclient:nonNamespaced
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=enu
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Build",type=string,JSONPath=`.spec.build`
// +kubebuilder:printcolumn:name="Nodes",type=integer,JSONPath=`.status.nodes`
// +kubebuilder:printcolumn:name="Upgraded",type=integer,JSONPath=`.status.upgraded`
// +kubebuilder:printcolumn:name="Complete",type=string,JSONPath=`.status.conditions[?(@.type=="Complete")].reason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type EdgeNodeUpgrade struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec EdgeNodeUpgradeSpec `json:"spec"`
	// +optional
	Status EdgeNodeUpgradeStatus `json:"status,omitempty"`
}

// EdgeNodeUpgradeList is a list of EdgeNodeUpgrades.
// +kubebuilder:object:root=true
type EdgeNodeUpgradeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []EdgeNodeUpgrade `json:"items"`
}

// GroupConcurrency returns the concurrency of a group.
func (g *UpgradeGroup) GroupConcurrency() int {
	return int(ptr.Deref(g.Concurrency, 1))
}

// DrainTimeoutOrDefault returns the drain timeout of the upgrade.
func (s *EdgeNodeUpgradeSpec) DrainTimeoutOrDefault() time.Duration {
	return ptr.Deref(s.DrainTimeout, metav1.Duration{Duration: DefaultDrainTimeout}).Duration
}

// NodeTimeoutOrDefault returns the per-node wait of the upgrade.
func (s *EdgeNodeUpgradeSpec) NodeTimeoutOrDefault() time.Duration {
	return ptr.Deref(s.NodeTimeout, metav1.Duration{Duration: DefaultNodeTimeout}).Duration
}
