package v1alpha1

import "strings"

// Namespace is where 2k8s-hub runs, and where edge nodes read the ConfigMaps meant for them.
const Namespace = "2k8s-edge"

// ConfigMaps in Namespace that edge nodes read.
const (
	// ArtifactsName has the SHA-256 sums of the builds' binaries: a key per build.
	ArtifactsName = "edge-artifacts"
	// KubeletConfigName has the KubeletConfiguration under KubeletConfigKey, as kubeadm's has.
	KubeletConfigName = "kubelet-config"
	KubeletConfigKey  = "kubelet"
	// NodeSettingsName has what nodes know of the cluster: hub-url, pod-signer and releases-url.
	NodeSettingsName = "node-settings"
)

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
	// TaintMaintenance keeps the pods of DaemonSets off a node while it is worked on. 2k8s-hub's
	// --maintenance-taint can name another.
	TaintMaintenance = "edge.2you.io/maintenance"
	// AnnotationTargetVersion is the JSON Target the agent installs.
	AnnotationTargetVersion = "edge.2you.io/target-version"
	// AnnotationVersion is the JSON Versions the agent runs.
	AnnotationVersion = "edge.2you.io/version"
	// AnnotationFailedTarget is the JSON Target the agent failed to install; it does not retry it.
	AnnotationFailedTarget = "edge.2you.io/failed-target"
	// AnnotationSettings is a hash of the cluster's settings and CAs that the node works with. It is the
	// same on all nodes that have the current ones.
	AnnotationSettings = "edge.2you.io/settings"
	// AnnotationUpgrade is 2k8s-hub's JSON record of the upgrade working on the node.
	AnnotationUpgrade = "edge.2you.io/upgrade"

	// AnnotationConversion is 2k8s-hub's JSON record of a node that is or was converted from
	// KubeEdge, with what a revert takes off it again.
	AnnotationConversion = "edge.2you.io/conversion"
	// AnnotationNodeGroup is the KubeEdge NodeGroup that the node's site was last in step with.
	AnnotationNodeGroup = "edge.2you.io/nodegroup"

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

	// LabelConversion marks a node that was given to a conversion from KubeEdge. It is a hash of
	// AnnotationConversion, which a kubelet could write: a record with another hash is not used.
	// It ends in -switching while the node may change sides.
	LabelConversion = "edge.2you.io.node-restriction.kubernetes.io/conversion"

	// LabelSwitch is the UID of the EdgeNodeUpgrade that is switching the node. It vouches for
	// AnnotationUpgrade, which a kubelet could write to get a bootstrap token. Once the Job may
	// work, "." and the Unix time follow by when the host has decided.
	LabelSwitch = "edge.2you.io.node-restriction.kubernetes.io/switch"

	// LabelHostStep is the revision of the last host step that has succeeded on the node. Only 2k8s-hub
	// can write it: a node cannot say itself that it had the step.
	LabelHostStep = "edge.2you.io.node-restriction.kubernetes.io/host-step"

	// TaintPodCIDRPending keeps pods off a node until 2k8s-hub has set its podCIDR.
	TaintPodCIDRPending = "edge.2you.io/pod-cidr-pending"

	// ConditionEdgeConnected says whether the node has a tunnel.
	ConditionEdgeConnected = "EdgeConnected"
	// ConditionEdgeSoftwareCurrent says whether the node runs its target versions and config.
	ConditionEdgeSoftwareCurrent = "EdgeSoftwareCurrent"
	// ConditionEdgeKubeletUnreachable says that the core cannot dial the node's kubelet by the
	// Node's address and port, and why. A node that never had the problem has no such condition.
	ConditionEdgeKubeletUnreachable = "EdgeKubeletUnreachable"

	// LabelEdgeRole marks edge nodes of every kind. A kubelet may not set it: 2k8s-hub does.
	LabelEdgeRole = "node-role.kubernetes.io/edge"

	// SignerKubeAPIServing is the signer of the serving certificates of 2k8s-kube-api, for
	// 127.0.0.1 and the common name KubeAPINamePrefix + node.
	SignerKubeAPIServing = "edge.2you.io/kube-api-serving"
	KubeAPINamePrefix    = "2k8s-kube-api:"
)

// KubeletPort is the port of the kubelets of all edge nodes, unless 2k8s-hub's --kubelet-port and the
// kubelets' config have another. The hosts of the control plane dial nothing else on it: neither
// Kubernetes, its distributions nor IANA's registry use it.
const KubeletPort = 10450

// Reasons of the EdgeKubeletUnreachable condition.
const (
	ReasonAddressShared = "AddressShared"
	ReasonOtherPort     = "OtherPort"
	ReasonReachable     = "Reachable"
)

// PodAPIAddress is where the pods of every edge node reach its 2k8s-kube-api, which is
// kubernetes.default there. It is link-local: no router carries it, and the apiserver refuses it in
// Endpoints and EndpointSlices, should a client send back what it has read on a node.
const PodAPIAddress = "169.254.20.11"

// APIServiceNames are the names of the Service default/kubernetes; the last one also goes with the
// cluster's domain behind it.
var APIServiceNames = []string{"kubernetes", "kubernetes.default", "kubernetes.default.svc"}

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
