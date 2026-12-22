package v1alpha1

import (
	"cmp"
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
	// ReasonNoKubeEdge: a conversion without KubeEdge's CRDs, or the right to read them.
	ReasonNoKubeEdge = "NoKubeEdge"
	// ReasonNotConfigured: a conversion without usable settings, see deploy/kubeedge, or a host step
	// without its PodTemplate or rights, see deploy/host-step.
	ReasonNotConfigured = "NotConfigured"
)

// UpgradeMode is what an EdgeNodeUpgrade does with its nodes.
// +kubebuilder:validation:Enum=Upgrade;Convert;Revert
type UpgradeMode string

const (
	// ModeUpgrade installs other versions on 2k8s-edge nodes.
	ModeUpgrade UpgradeMode = "Upgrade"
	// ModeConvert makes KubeEdge nodes 2k8s-edge nodes.
	ModeConvert UpgradeMode = "Convert"
	// ModeRevert makes converted nodes KubeEdge nodes again.
	ModeRevert UpgradeMode = "Revert"
)

// Defaults of EdgeNodeUpgradeSpec.
const (
	DefaultDrainTimeout = 10 * time.Minute
	DefaultNodeTimeout  = 20 * time.Minute
	DefaultSettleTime   = 90 * time.Second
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

// UpgradeGroup is a group of nodes, worked on in parallel with the other groups.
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
// +kubebuilder:validation:XValidation:rule="has(self.mode) == has(oldSelf.mode) && has(self.build) == has(oldSelf.build) && has(self.versions) == has(oldSelf.versions) && has(self.concurrency) == has(oldSelf.concurrency)",message="mode, build, versions and concurrency cannot be changed"
// +kubebuilder:validation:XValidation:rule="has(self.mode) && self.mode == 'Revert' ? !has(self.build) && !has(self.versions) : has(self.build) && has(self.versions)",message="build and versions are required, but not allowed with mode Revert"
// +kubebuilder:validation:XValidation:rule="!has(self.mode) || self.mode == 'Upgrade' || has(self.nodes) && size(self.nodes) > 0 || has(self.groups) && size(self.groups) > 0",message="modes Convert and Revert need nodes or groups"
// +kubebuilder:validation:XValidation:rule="(has(self.evictApplications) && self.evictApplications) == (has(oldSelf.evictApplications) && oldSelf.evictApplications)",message="evictApplications cannot be changed"
// +kubebuilder:validation:XValidation:rule="has(self.hostStep) == has(oldSelf.hostStep)",message="hostStep cannot be added or removed"
// +kubebuilder:validation:XValidation:rule="!has(self.hostStep) || !has(self.mode) || self.mode == 'Upgrade'",message="hostStep is for mode Upgrade only"
// +kubebuilder:validation:XValidation:rule="!has(self.hostStep) || !has(self.hostStep.withoutDrain) || !self.hostStep.withoutDrain || !has(self.evictApplications) || !self.evictApplications",message="hostStep.withoutDrain and evictApplications exclude each other"
// +kubebuilder:validation:XValidation:rule="!(has(oldSelf.stop) && oldSelf.stop) || (has(self.stop) && self.stop)",message="stop cannot be undone"
type EdgeNodeUpgradeSpec struct {
	// Mode is Upgrade when unset. Convert switches KubeEdge nodes to 2k8s-edge, and Revert switches
	// converted ones back; both work only on a cluster with KubeEdge.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="mode is immutable"
	// +optional
	Mode UpgradeMode `json:"mode,omitempty"`

	// Build is the 2k8s build; nodes get it as the label 2you.io/version when upgraded or converted.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="build is immutable"
	// +optional
	Build string `json:"build,omitempty"`

	// Versions are the target versions of the build.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="versions are immutable"
	// +optional
	Versions Versions `json:"versions,omitzero"`

	// Groups are worked on in parallel; a node is in the first group that selects it, and nodes no
	// group selects form a last group. With mode Convert or Revert, and no nodes given, these are left alone.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="groups are immutable"
	// +optional
	Groups []UpgradeGroup `json:"groups,omitempty"`

	// Concurrency is how many nodes of the last group, those in none of the groups, are worked on at
	// a time; 1 when unset.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="concurrency is immutable"
	// +optional
	Concurrency *int32 `json:"concurrency,omitempty"`

	// Nodes, when set, are the only nodes worked on; empty means every 2k8s-edge node, or with mode
	// Convert or Revert those that the groups select.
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

	// NodeTimeout limits the wait for a node to be Ready on the target versions, or as what it was
	// switched to; 20m when unset.
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('0s')",message="nodeTimeout must be a duration such as 10m or 1h30m"
	// +optional
	NodeTimeout *metav1.Duration `json:"nodeTimeout,omitempty"`

	// EvictApplications also takes the pods of DaemonSets off a node, after the drain, with 2k8s-hub's
	// NoExecute taint for maintenance. They come back after the work, and must be Ready before the next
	// node starts. It is for work that restarts containers; modes Convert and Revert always do it.
	// +optional
	EvictApplications bool `json:"evictApplications,omitempty"`

	// SettleTime is the wait once these DaemonSets are Ready again, such as for health checks; 90s when unset.
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('0s')",message="settleTime must be a duration such as 90s or 2m"
	// +optional
	SettleTime *metav1.Duration `json:"settleTime,omitempty"`

	// HostStep runs a pod of the owner of the cluster on each node in its turn, before the node gets the
	// target versions, and stops the group if it fails. It needs deploy/host-step.
	// +optional
	HostStep *HostStep `json:"hostStep,omitempty"`

	// Stop, once true, starts no further node; nodes in progress end as usual.
	// +optional
	Stop bool `json:"stop,omitempty"`
}

// HostStep asks for the step that the owner of the cluster has for the hosts of its edge nodes.
// +kubebuilder:validation:XValidation:rule="self.revision == oldSelf.revision && (has(self.withoutDrain) && self.withoutDrain) == (has(oldSelf.withoutDrain) && oldSelf.withoutDrain)",message="hostStep is immutable"
type HostStep struct {
	// Revision is what the label edge.2you.io/host-step of PodTemplate 2k8s-edge-host/host-step must be
	// for the step to run. A node that has had the step of this revision does not get it again.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`
	Revision string `json:"revision"`
	// WithoutDrain runs the step without a cordon and a drain on nodes that have the target versions
	// already. It is for steps that disturb no pods.
	// +optional
	WithoutDrain bool `json:"withoutDrain,omitempty"`
}

// NodeFailure is a node that was not upgraded or switched, with the reason.
type NodeFailure struct {
	// +kubebuilder:validation:MaxLength=253
	Node string `json:"node"`
	// +kubebuilder:validation:MaxLength=1024
	Reason string `json:"reason"`
}

// BlockedNode is a node that 2k8s-hub cannot go on with.
type BlockedNode struct {
	// +kubebuilder:validation:MaxLength=253
	Node string `json:"node"`
	// +kubebuilder:validation:MaxLength=1024
	Reason string      `json:"reason"`
	Since  metav1.Time `json:"since"`
	// TimedOut is true once a try after nodeTimeout has failed too: the node fails.
	// +optional
	TimedOut bool `json:"timedOut,omitempty"`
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
	// Upgraded counts the nodes that run the target versions under this upgrade's build, or with
	// mode Convert or Revert what they were to be switched to.
	// +optional
	Upgraded int32 `json:"upgraded,omitempty"`
	// InProgress counts the nodes being upgraded now.
	// +optional
	InProgress int32 `json:"inProgress,omitempty"`
	// Pending lists the nodes skipped because they have no tunnel, or with mode Convert or Revert
	// because they are not Ready. With a host step, also those that need it and are not Ready, or
	// cannot get it as the PodTemplate is of another revision.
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
	// Blocked lists the nodes that 2k8s-hub cannot go on with, as the cluster refuses it something. It
	// tries again until nodeTimeout has passed since then; then the node fails.
	// +listType=atomic
	// +optional
	Blocked []BlockedNode `json:"blocked,omitempty"`
	// Renewing is, as JSON, the Node that takes the place of one with another podCIDR, until it is
	// there: 2k8s-hub makes it from here if it was stopped after it had deleted the old one.
	// +optional
	Renewing string `json:"renewing,omitempty"`
}

// EdgeNodeUpgrade upgrades the kubelet and 2k8s-kube-api of 2k8s-edge nodes, group by group, or
// switches nodes between KubeEdge and 2k8s-edge.
// +genclient
// +genclient:nonNamespaced
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=enu
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.spec.mode`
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

// ModeOrDefault returns the mode of the upgrade.
func (s *EdgeNodeUpgradeSpec) ModeOrDefault() UpgradeMode { return cmp.Or(s.Mode, ModeUpgrade) }

// DrainTimeoutOrDefault returns the drain timeout of the upgrade.
func (s *EdgeNodeUpgradeSpec) DrainTimeoutOrDefault() time.Duration {
	return ptr.Deref(s.DrainTimeout, metav1.Duration{Duration: DefaultDrainTimeout}).Duration
}

// NeedsMaintenance reports whether the pods of DaemonSets leave a node for the work on it.
func (s *EdgeNodeUpgradeSpec) NeedsMaintenance() bool {
	return s.EvictApplications || s.ModeOrDefault() != ModeUpgrade
}

// SettleTimeOrDefault returns the wait after a node's DaemonSets are Ready again.
func (s *EdgeNodeUpgradeSpec) SettleTimeOrDefault() time.Duration {
	return ptr.Deref(s.SettleTime, metav1.Duration{Duration: DefaultSettleTime}).Duration
}

// NodeTimeoutOrDefault returns the per-node wait of the upgrade.
func (s *EdgeNodeUpgradeSpec) NodeTimeoutOrDefault() time.Duration {
	return ptr.Deref(s.NodeTimeout, metav1.Duration{Duration: DefaultNodeTimeout}).Duration
}
