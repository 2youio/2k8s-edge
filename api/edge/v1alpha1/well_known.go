package v1alpha1

import "strings"

// Namespace is where 2k8s-hub runs, and where edge nodes read the ConfigMaps meant for them.
const Namespace = "2k8s-edge"

// Labels, annotations and conditions shared by 2k8s-hub and the node agent.
const (
	// LabelSite names a node's site; a Site of the same name holds its settings.
	LabelSite = "topology.2you.io/site"
	// LabelEdgeAgent marks 2k8s-edge nodes with the value EdgeAgent2k8sEdge.
	LabelEdgeAgent    = "capability.2you.io/edge-agent"
	EdgeAgent2k8sEdge = "2k8s-edge"
	// LabelBuild is the node's 2k8s build, set by 2k8s-hub when the node reports the target.
	LabelBuild = "2you.io/version"

	// AnnotationUpgradeCordon marks a cordon as an upgrade's; its value names the upgrade.
	AnnotationUpgradeCordon = "2you.io/upgrade-cordon"
	// AnnotationTargetVersion is the JSON Target the agent installs.
	AnnotationTargetVersion = "edge.2you.io/target-version"
	// AnnotationVersion is the JSON Versions the agent runs.
	AnnotationVersion = "edge.2you.io/version"
	// AnnotationFailedTarget is the JSON Target the agent failed to install; it does not retry it.
	AnnotationFailedTarget = "edge.2you.io/failed-target"
	// AnnotationUpgrade is 2k8s-hub's JSON record of the upgrade working on the node.
	AnnotationUpgrade = "edge.2you.io/upgrade"

	// Site values copied onto nodes; a node label of the same name overrides them.
	AnnotationAutonomySeconds = "edge.2you.io/autonomy-seconds"
	AnnotationSiteLocal       = "edge.2you.io/site-local"

	// LabelServiceSiteLocal on a Service, with the value "false", shows its endpoints of every
	// site on edge nodes.
	LabelServiceSiteLocal = "service.2you.io/site-local"

	// KeyAutonomy with the value "false", as a pod's label or annotation, leaves its tolerations alone.
	KeyAutonomy = "edge.2you.io/autonomy"

	// LabelClusterDNS and LabelNodeIP give per-node kubelet values, each one IPv4 address.
	LabelClusterDNS = "edge.2you.io/cluster-dns"
	LabelNodeIP     = "edge.2you.io/node-ip"

	// LabelVirtualIP is the address at which the core dials the node's kubelet, given by 2k8s-hub
	// where kube-apiserver has no egress selector. NodeRestriction keeps kubelets from writing it.
	LabelVirtualIP = "edge.2you.io.node-restriction.kubernetes.io/virtual-ip"

	// TaintPodCIDRPending keeps pods off a node until 2k8s-hub has set its podCIDR.
	TaintPodCIDRPending = "edge.2you.io/pod-cidr-pending"

	// ConditionEdgeSoftwareCurrent says whether the node runs its target versions and config.
	ConditionEdgeSoftwareCurrent = "EdgeSoftwareCurrent"

	// LabelEdgeRole marks edge nodes of every kind. A kubelet may not set it: 2k8s-hub does.
	LabelEdgeRole = "node-role.kubernetes.io/edge"

	// SignerKubeAPIServing is the signer of the serving certificates of 2k8s-kube-api, for
	// 127.0.0.1 and the common name KubeAPINamePrefix + node.
	SignerKubeAPIServing = "edge.2you.io/kube-api-serving"
	KubeAPINamePrefix    = "2k8s-kube-api:"
)

// NodeUserPrefix and NodesGroup are the user and the group of a node's certificate.
const (
	NodeUserPrefix = "system:node:"
	NodesGroup     = "system:nodes"
	// BootstrapGroup is the group of the bootstrap tokens of nodes to be, see deploy/node.
	BootstrapGroup = "system:bootstrappers:2k8s-edge"
	// BootstrapUserPrefix is before the id of a bootstrap token in its user name.
	BootstrapUserPrefix = "system:bootstrap:"
)

// NodeOfUser returns the name of the node that a user is, if it is one.
func NodeOfUser(user string) (string, bool) {
	name, ok := strings.CutPrefix(user, NodeUserPrefix)
	return name, ok && name != ""
}

// Reasons of the EdgeSoftwareCurrent condition.
const (
	ReasonCurrent          = "Current"
	ReasonInstalling       = "Installing"
	ReasonFetchFailed      = "FetchFailed"
	ReasonDigestMismatch   = "DigestMismatch"
	ReasonInstallFailed    = "InstallFailed"
	ReasonRolledBack       = "RolledBack"
	ReasonConfigInvalid    = "ConfigInvalid"
	ReasonConfigRolledBack = "ConfigRolledBack"
)

// Target is the value of AnnotationTargetVersion.
type Target struct {
	// Upgrade is the UID of the EdgeNodeUpgrade, so that a second try is a new target.
	Upgrade string `json:"upgrade,omitempty"`
	Build   string `json:"build"`
	Versions
}
