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

// ConfigMap in Namespace with the settings of all Sites, which 2k8s-hub reads.
const (
	SiteSettingsName = "site-settings"
	SiteSettingsKey  = "sites"
)

// FinalizerSite keeps a Site until its nodes and its IPPool are gone.
const FinalizerSite = "edge.2you.io/site"

// LabelPoolSite on a Calico IPPool names the Site whose pool it is.
const LabelPoolSite = "edge.2you.io/site"

// AnnotationPoolDisabled on such an IPPool is when 2k8s-hub disabled it to delete it with its Site.
const AnnotationPoolDisabled = "edge.2you.io/disabled-at"

// Labels, annotations and conditions shared by 2k8s-hub and the node agent.
const (
	// LabelSite names a node's site; a Site of the same name holds its settings.
	LabelSite = "topology.2you.io/site"
	// LabelEdgeAgent marks 2k8s-edge nodes with the value EdgeAgent2k8sEdge.
	LabelEdgeAgent    = "capability.2you.io/edge-agent"
	EdgeAgent2k8sEdge = "2k8s-edge"
	// LabelBuild is the node's 2k8s build, set by deploy/scripts/upgrade-node.sh once the node runs it.
	LabelBuild = "2you.io/version"

	// AnnotationTargetVersion is the JSON Target the agent installs.
	AnnotationTargetVersion = "edge.2you.io/target-version"
	// AnnotationVersion is the JSON Versions the agent runs.
	AnnotationVersion = "edge.2you.io/version"
	// AnnotationFailedTarget is the JSON Target the agent failed to install; it does not retry it.
	AnnotationFailedTarget = "edge.2you.io/failed-target"
	// AnnotationSettings is a hash of the cluster's settings and CAs that the node works with. It is the
	// same on all nodes that have the current ones.
	AnnotationSettings = "edge.2you.io/settings"
	// AnnotationNodeGroup is the KubeEdge NodeGroup that the node's site was last in step with.
	AnnotationNodeGroup = "edge.2you.io/nodegroup"
	// AnnotationZone is the zone that 2k8s-hub gave the node for its site.
	AnnotationZone = "edge.2you.io/zone"

	// Site values copied onto nodes; a node label of the same name overrides them.
	AnnotationAutonomySeconds = "edge.2you.io/autonomy-seconds"
	AnnotationSiteLocal       = "edge.2you.io/site-local"

	// LabelServiceSiteLocal on a Service, with the value "false", shows its endpoints of every
	// site on edge nodes.
	LabelServiceSiteLocal = "service.2you.io/site-local"

	// AnnotationZonesRefreshed on a Service is when 2k8s-hub last had Kubernetes write the zones of its endpoints.
	AnnotationZonesRefreshed = "edge.2you.io/zones-refreshed"

	// KeyAutonomy with the value "false", as a pod's label or annotation, leaves its tolerations alone.
	KeyAutonomy = "edge.2you.io/autonomy"

	// LabelClusterDNS and LabelNodeIP give per-node kubelet values, each one IPv4 address.
	LabelClusterDNS = "edge.2you.io/cluster-dns"
	LabelNodeIP     = "edge.2you.io/node-ip"

	// LabelHostStep is the revision of the last host step that has succeeded on the node, set by
	// upgrade-node.sh. A node cannot write it, and so not say itself that it had the step.
	LabelHostStep = "edge.2you.io.node-restriction.kubernetes.io/host-step"

	// TaintPodCIDRPending keeps pods off a node until 2k8s-hub has set its podCIDR, or sees that it needs none.
	TaintPodCIDRPending = "edge.2you.io/pod-cidr-pending"

	// ConditionEdgeConnected says whether the node has a tunnel.
	ConditionEdgeConnected = "EdgeConnected"
	// ConditionEdgeSoftwareCurrent says whether the node runs its target versions and config.
	ConditionEdgeSoftwareCurrent = "EdgeSoftwareCurrent"
	// ConditionEdgeKubeletUnreachable says that the core cannot dial the node's kubelet by the
	// Node's address and port, and why. A node that never had the problem has no such condition.
	ConditionEdgeKubeletUnreachable = "EdgeKubeletUnreachable"
	// ConditionEdgeLocalWritesDelivered says whether the core has what the node kept of the writes during an outage.
	// A node that never had a problem with that has no such condition.
	ConditionEdgeLocalWritesDelivered = "EdgeLocalWritesDelivered"
	// AnnotationLocalWritesCleared has the highest number, of those in that condition's message, that an
	// administrator has dealt with.
	AnnotationLocalWritesCleared = "edge.2you.io/local-writes-cleared"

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

// ReasonEndpointZonesOutdated is that of an event on a node whose endpoints keep the zone that it had before.
const ReasonEndpointZonesOutdated = "EndpointZonesOutdated"

// Reasons of the EdgeLocalWritesDelivered condition.
const (
	ReasonDelivered   = "Delivered"
	ReasonSetAside    = "SetAside"
	ReasonRecordsLost = "RecordsLost"
	ReasonWaiting     = "Waiting"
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
	ReasonCurrent        = "Current"
	ReasonInstalling     = "Installing"
	ReasonFetchFailed    = "FetchFailed"
	ReasonDigestMismatch = "DigestMismatch"
	ReasonInstallFailed  = "InstallFailed"
	// ReasonRefused: the host cannot get the containerd or runc of the target. Nothing was stopped.
	ReasonRefused          = "Refused"
	ReasonRolledBack       = "RolledBack"
	ReasonConfigInvalid    = "ConfigInvalid"
	ReasonConfigRolledBack = "ConfigRolledBack"
)

// Target is the value of AnnotationTargetVersion.
type Target struct {
	// Upgrade names the upgrade, so that a second try is a new target. Without it this is the way back.
	Upgrade string `json:"upgrade,omitempty"`
	Build   string `json:"build"`
	Versions
}

// Versions names the edge software of a build.
type Versions struct {
	Kubelet string `json:"kubelet"`
	KubeAPI string `json:"kubeApi"`
	// Containerd and Runc take the place of the host's own; without them, a node keeps what it has.
	Containerd string `json:"containerd,omitempty"`
	Runc       string `json:"runc,omitempty"`
}

// HostsOwn is reported as the version of a containerd or runc that is not from a build. An empty one is
// that of a node agent that cannot change it.
const HostsOwn = "host"

// Has reports whether a node that runs v has all that want names.
func (v Versions) Has(want Versions) bool {
	return v.Kubelet == want.Kubelet && v.KubeAPI == want.KubeAPI &&
		(want.Containerd == "" || v.Containerd == want.Containerd) && (want.Runc == "" || v.Runc == want.Runc)
}

func (v Versions) String() string {
	s := "kubelet " + v.Kubelet + " and 2k8s-kube-api " + v.KubeAPI
	for _, c := range []struct{ name, version string }{{"containerd", v.Containerd}, {"runc", v.Runc}} {
		if c.version != "" && c.version != HostsOwn {
			s += ", " + c.name + " " + c.version
		}
	}
	return s
}
