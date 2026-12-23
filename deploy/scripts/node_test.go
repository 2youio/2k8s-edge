package scripts

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/apitest"
)

const (
	kubeEdgeKubelet = "v1.32.10-kubeedge-v1.23.1"
	noted           = "edge.2you.io.node-restriction.kubernetes.io/pod-cidr"
	seal            = "edge.2you.io.node-restriction.kubernetes.io/conversion"
	conversion      = "edge.2you.io/conversion"
	agentRole       = "node-role.kubernetes.io/agent"
)

var syncs = schema.GroupVersionResource{Group: "reliablesyncs.kubeedge.io", Version: "v1alpha1", Resource: "clusterobjectsyncs"}

// newKubeEdge has a node of KubeEdge, and tests ../kubeedge/node.sh.
func newKubeEdge(t *testing.T) *cluster {
	c := newCluster(t, "../kubeedge/node.sh")
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge-1", Labels: map[string]string{edgev1.LabelBuild: "old", "a": "b", "own": "x"},
		Annotations: map[string]string{"note": "of \"others\"\n\\ <x>"}},
		Spec: corev1.NodeSpec{PodCIDR: "10.1.2.0/24", PodCIDRs: []string{"10.1.2.0/24"}, ProviderID: "a://b", Unschedulable: true,
			Taints: []corev1.Taint{{Key: "x", Value: "y", Effect: corev1.TaintEffectNoExecute}}},
		Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{KubeletVersion: kubeEdgeKubelet}, Addresses: []corev1.NodeAddress{{Type: "InternalIP", Address: "10.0.0.1"}}}}
	setCondition(n, "Ready", "True", "", `it's "ready"`)
	c.api.Put(n)
	c.noted()
	c.api.Put(c.pod("agent", "DaemonSet"))
	return c
}

// noted makes KubeEdge's note about the Node as it is.
func (c *cluster) noted() string {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(syncs.GroupVersion().WithKind("ClusterObjectSync"))
	u.SetName("edge-1." + string(c.node().UID))
	c.api.Put(u)
	return u.GetName()
}

// cloudcore removes the notes about Nodes that are gone, half a second later.
func (c *cluster) cloudcore() {
	stop, stopped := make(chan struct{}), make(chan struct{})
	c.t.Cleanup(func() { close(stop); <-stopped })
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			case <-time.After(500 * time.Millisecond):
			}
			if c.api.Get(apitest.Nodes, "", "edge-1", &corev1.Node{}) {
				continue // it does so only while there is none
			}
			for _, u := range apitest.List[metav1.PartialObjectMetadata](c.api, syncs) {
				c.api.Delete(syncs, "", u.Name)
			}
		}
	}()
}

func (c *cluster) copies() int { return len(apitest.List[corev1.ConfigMap](c.api, apitest.ConfigMaps)) }

var renew = []string{"renew", "--node", "edge-1", "--copy", "default/edge-1-copy"}

// renewed checks that the Node is a new one with all but the podCIDR.
func (c *cluster) renewed(old *corev1.Node) {
	c.t.Helper()
	n := c.node()
	want := old.DeepCopy()
	want.Labels[noted] = "10.1.2.0_24"
	want.Spec.PodCIDR, want.Spec.PodCIDRs = "", nil
	if n.UID == old.UID || !maps.Equal(n.Labels, want.Labels) || !maps.Equal(n.Annotations, want.Annotations) || !equality.Semantic.DeepEqual(n.Spec, want.Spec) ||
		!equality.Semantic.DeepEqual(n.Status, want.Status) {
		c.t.Errorf("got  %+v\nwant %+v", n, want)
	}
	if c.copies() != 0 {
		c.t.Error("the ConfigMap is left")
	}
	if c.api.Get(syncs, "", "edge-1."+string(old.UID), &metav1.PartialObjectMetadata{}) {
		c.t.Error("the new Node was made before KubeEdge has forgotten the old one")
	}
}

func TestRenew(t *testing.T) {
	t.Parallel()
	c := newKubeEdge(t)
	c.cloudcore()
	old := c.node()
	c.want(0, "", renew...)
	c.renewed(old)
	c.want(0, "no podCIDR already", renew...)

	// The way back gives it the old podCIDR again.
	c.want(0, "", "kubeedge", "--node", "edge-1")
	if n := c.node(); !equality.Semantic.DeepEqual(n.Spec, old.Spec) || !maps.Equal(n.Labels, old.Labels) {
		t.Errorf("%+v", n)
	}
}

func TestRenewRefused(t *testing.T) {
	t.Parallel()
	for want, f := range map[string]func(*cluster){
		"KubeEdge does not run": func(c *cluster) { c.edit(func(n *corev1.Node) { n.Status.NodeInfo.KubeletVersion = "v1.34.2" }) },
		"it has finalizers":     func(c *cluster) { c.edit(func(n *corev1.Node) { n.Finalizers = []string{"a/b"} }) },
		"more than one podCIDR": func(c *cluster) {
			c.edit(func(n *corev1.Node) { n.Spec.PodCIDRs = append(n.Spec.PodCIDRs, "fd00::/64") })
		},
		"not drained: default/web": func(c *cluster) { c.api.Put(c.pod("web", "ReplicaSet")) },
		"is not of a renewal of": func(c *cluster) {
			c.api.Put(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "edge-1-copy"}, Data: map[string]string{"name": "edge-2"}})
		},
		"there is no Node":          func(c *cluster) { c.api.Delete(apitest.Nodes, "", "edge-1") },
		"KubeEdge must take part 5": func(c *cluster) { c.edit(func(n *corev1.Node) { setCondition(n, "Ready", "Unknown", "", "") }) },
	} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			c := newKubeEdge(t)
			f(c)
			code := 2
			if w, ok := strings.CutSuffix(want, " 5"); ok {
				code, want = 5, w
			}
			c.want(code, want, renew...)
			if strings.Contains(c.calls(), "delete") || strings.Contains(c.calls(), "create") {
				t.Errorf("something was changed:\n%s", c.calls())
			}
		})
	}
}

// TestRenewWithoutCloudcore ends unfinished, and goes on later.
func TestRenewWithoutCloudcore(t *testing.T) {
	t.Parallel()
	c := newKubeEdge(t)
	old := c.node()
	c.want(4, "ClusterObjectSync", append(slices.Clone(renew), "--timeout", "2s")...)
	if c.copies() != 1 || c.api.Get(apitest.Nodes, "", "edge-1", &corev1.Node{}) {
		t.Error("the copy is gone, or there is a Node")
	}
	c.cloudcore()
	c.want(0, "", renew...)
	c.renewed(old)
}

// TestRenewInBetween: a Node that edgecore makes while there is none is replaced too.
func TestRenewInBetween(t *testing.T) {
	t.Parallel()
	c := newKubeEdge(t)
	old := c.node()
	made := make(chan struct{})
	go func() {
		defer close(made)
		for c.api.Get(apitest.Nodes, "", "edge-1", &corev1.Node{}) {
			time.Sleep(10 * time.Millisecond)
		}
		c.api.Put(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge-1", Labels: map[string]string{"new": "yes"}},
			Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{KubeletVersion: kubeEdgeKubelet}}})
		c.noted()
	}()
	c.cloudcore()
	c.want(0, "", renew...)
	<-made
	c.renewed(old)
}

var convert = []string{"2k8s-edge", "--node", "edge-1", "--labels", "topology.2you.io/site=berlin,own=y,empty=", "--taints", "node-role.kubernetes.io/edge:NoSchedule,k=v:NoExecute,x=z:NoExecute"}

func (c *cluster) converted() {
	c.t.Helper()
	n := c.node()
	want := map[string]string{edgev1.LabelBuild: "old", "a": "b", "own": "x", "empty": "", edgev1.LabelSite: "berlin", edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge, seal: n.Labels[seal]}
	taints := []corev1.Taint{{Key: "x", Value: "y", Effect: "NoExecute"}, {Key: edgev1.TaintPodCIDRPending, Effect: "NoSchedule"}, {Key: edgev1.LabelEdgeRole, Effect: "NoSchedule"},
		{Key: "k", Value: "v", Effect: "NoExecute"}}
	if !maps.Equal(n.Labels, want) || !slices.Equal(n.Spec.Taints, taints) || !n.Spec.Unschedulable {
		c.t.Errorf("labels %v, taints %v", n.Labels, n.Spec.Taints)
	}
}

func TestNodeThereAndBack(t *testing.T) {
	t.Parallel()
	c := newKubeEdge(t)
	old := c.node()
	c.want(0, "", convert...)
	c.converted()
	c.want(0, "", convert...) // nothing more
	c.converted()
	if strings.Contains(c.calls(), "patch") {
		t.Errorf("calls:\n%s", c.calls())
	}
	// It works as a 2k8s-edge node, and gets a label more.
	c.edit(func(n *corev1.Node) {
		n.Spec.Taints = slices.DeleteFunc(n.Spec.Taints, func(t corev1.Taint) bool { return t.Key == edgev1.TaintPodCIDRPending })
		n.Labels[edgev1.LabelBuild], n.Labels[edgev1.LabelHostStep] = "new", "r1"
		for _, k := range []string{edgev1.AnnotationTargetVersion, edgev1.AnnotationVersion, edgev1.AnnotationSettings, edgev1.AnnotationAutonomySeconds, before} {
			n.Annotations[k] = "x"
		}
		setCondition(n, edgev1.ConditionEdgeConnected, "True", "", "")
		setCondition(n, edgev1.ConditionEdgeSoftwareCurrent, "True", "", "")
	})
	c.want(0, "", append(slices.Clone(convert), "--labels", "more=1")...)
	c.want(0, "", "kubeedge", "--node", "edge-1")
	n := c.node()
	if !maps.Equal(n.Labels, old.Labels) || !maps.Equal(n.Annotations, old.Annotations) || !equality.Semantic.DeepEqual(n.Spec, old.Spec) || len(n.Status.Conditions) != 1 {
		t.Errorf("got  %+v\nwant %+v", n, old)
	}
	c.want(0, "", "kubeedge", "--node", "edge-1")
	if strings.Contains(c.calls(), "patch") {
		t.Errorf("calls:\n%s", c.calls())
	}
}

// TestWayBackFails: edgecore has not started, so the Node still has the version of 2k8s-edge's kubelet.
func TestWayBackFails(t *testing.T) {
	t.Parallel()
	c := newKubeEdge(t)
	c.want(0, "", convert...)
	c.edit(func(n *corev1.Node) { n.Status.NodeInfo.KubeletVersion = "v1.34.2" })
	back := []string{"kubeedge", "--node", "edge-1"}
	c.want(0, "", back...)
	c.want(0, "", back...) // keeps the build of before
	if n := c.node(); n.Labels[edgev1.LabelBuild] != "old" || n.Labels[edgev1.LabelEdgeAgent] != "" || len(n.Spec.Taints) != 1 {
		t.Errorf("%+v", n)
	}
	c.want(0, "", convert...)
	c.converted()

	c.want(0, "", back...)
	c.edit(func(n *corev1.Node) { n.Labels[edgev1.LabelEdgeAgent] = edgev1.EdgeAgent2k8sEdge })
	c.want(2, "was not converted", convert...)
	c.edit(func(n *corev1.Node) {
		delete(n.Labels, edgev1.LabelEdgeAgent)
		n.Status.NodeInfo.KubeletVersion = kubeEdgeKubelet
	})
	c.want(0, "", back...)
	if n := c.node(); n.Labels[seal] != "" {
		t.Errorf("labels %v", n.Labels)
	}
}

// TestNodeToldLate: the kubelet of the new side has written its version before node.sh comes.
func TestNodeToldLate(t *testing.T) {
	t.Parallel()
	c := newKubeEdge(t)
	version := func(v string) { c.edit(func(n *corev1.Node) { n.Status.NodeInfo.KubeletVersion = v }) }
	c.edit(func(n *corev1.Node) { n.Labels[edgev1.LabelEdgeRole], n.Labels[agentRole] = "", "" }) // as KubeEdge does
	old := c.node()
	version("v1.34.2")
	c.want(0, "", convert...)
	n := c.node()
	if n.Labels[edgev1.LabelEdgeAgent] != edgev1.EdgeAgent2k8sEdge || n.Labels[seal] == "" || len(n.Spec.Taints) != 4 {
		t.Errorf("%+v", n)
	}

	version(kubeEdgeKubelet)
	c.want(0, "", "kubeedge", "--node", "edge-1")
	if n := c.node(); !maps.Equal(n.Labels, old.Labels) || !maps.Equal(n.Annotations, old.Annotations) || !equality.Semantic.DeepEqual(n.Spec, old.Spec) {
		t.Errorf("got  %+v\nwant %+v", n, old)
	}
	// And edgecore has failed after that.
	version("v1.34.2")
	c.want(0, "", convert...)
}

// TestForgedRecord: what a node writes into its record takes nothing off it.
func TestForgedRecord(t *testing.T) {
	t.Parallel()
	c := newKubeEdge(t)
	c.want(0, "", convert...)
	c.edit(func(n *corev1.Node) {
		n.Annotations[conversion] = `{"build":"z","labels":{"a":"b"},"taints":[{"key":"x","effect":"NoExecute"}]}`
	})
	c.want(0, "", "kubeedge", "--node", "edge-1")
	if n := c.node(); n.Labels["a"] != "b" || !hasTaint(n, "x") || n.Labels[edgev1.LabelBuild] == "z" {
		t.Errorf("%+v", n)
	}
}

// TestSimilarKeys: a longer key that ends the same, or one with another character for a dot, is another one.
func TestSimilarKeys(t *testing.T) {
	t.Parallel()
	c := newKubeEdge(t)
	c.edit(func(n *corev1.Node) {
		n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: "example.com/edge", Effect: "NoSchedule"})
		n.Labels["a-b"] = "x"
	})
	c.want(0, "", "2k8s-edge", "--node", "edge-1", "--taints", "edge:NoSchedule", "--labels", "a.b=y")
	if n := c.node(); !slices.ContainsFunc(n.Spec.Taints, func(t corev1.Taint) bool { return t.Key == "edge" }) || n.Labels["a.b"] != "y" {
		t.Errorf("labels %v, taints %v", n.Labels, n.Spec.Taints)
	}
}

func TestNodeRefused(t *testing.T) {
	t.Parallel()
	c := newKubeEdge(t)
	for want, args := range map[string][]string{
		"wrong options":            {"x"},
		"unknown option --copy":    {"kubeedge", "--copy", "a/b"},
		"--node must be":           {"kubeedge"},
		"--copy must be":           {"renew", "--node", "edge-1", "--copy", "a"},
		"'a b' is not <key>":       {"2k8s-edge", "--node", "edge-1", "--labels", "c=d,a b"},
		`'a="' is not <key>`:       {"2k8s-edge", "--node", "edge-1", "--labels", `a="`},
		"'a:Never' is not <key>[=": {"2k8s-edge", "--node", "edge-1", "--taints", "a:Never"},
		"there is no Node edge-2":  {"2k8s-edge", "--node", "edge-2"},
	} {
		c.want(2, want, args...)
	}
	c.edit(func(n *corev1.Node) { n.Status.NodeInfo.KubeletVersion = "v1.34.2" })
	c.want(2, "KubeEdge does not run", convert...)
	c.edit(func(n *corev1.Node) { n.Labels[edgev1.LabelEdgeRole] = "" }) // of an ingress node, or by 2k8s-hub
	c.want(2, "KubeEdge does not run", convert...)
	c.edit(func(n *corev1.Node) { n.Labels[agentRole] = "" })
	c.edit(func(n *corev1.Node) { n.Labels[edgev1.LabelEdgeAgent] = edgev1.EdgeAgent2k8sEdge })
	c.want(2, "was not converted", convert...)
	c.want(2, "was not converted", "kubeedge", "--node", "edge-1")
}

// TestNodeStoppedAnywhere stops each command at each call of kubectl, and then runs it again.
func TestNodeStoppedAnywhere(t *testing.T) {
	for name, tt := range map[string]struct {
		args    []string
		prepare func(*cluster)
		check   func(*cluster, *corev1.Node)
	}{
		"renew":     {renew, func(c *cluster) { c.cloudcore() }, func(c *cluster, old *corev1.Node) { c.renewed(old) }},
		"2k8s-edge": {convert, func(*cluster) {}, func(c *cluster, _ *corev1.Node) { c.converted() }},
		"kubeedge": {[]string{"kubeedge", "--node", "edge-1"}, func(c *cluster) {
			c.want(0, "", convert...)
			c.edit(func(n *corev1.Node) { setCondition(n, edgev1.ConditionEdgeConnected, "True", "", "") })
		}, func(c *cluster, _ *corev1.Node) {
			if n := c.node(); len(n.Labels) != 3 || len(n.Status.Conditions) != 1 || len(n.Spec.Taints) != 1 {
				c.t.Errorf("%+v", n)
			}
		}},
	} {
		c := newKubeEdge(t)
		tt.prepare(c)
		c.want(0, "", tt.args...)
		for i := 1; i <= strings.Count(c.calls(), "\n"); i++ {
			for _, how := range []string{"TERM before", "TERM after", "KILL before", "KILL after"} {
				t.Run(fmt.Sprintf("%s %s %d", name, how, i), func(t *testing.T) {
					t.Parallel()
					c := newKubeEdge(t)
					old := c.node()
					tt.prepare(c)
					c.write("stop", fmt.Sprintf("%d %s\n", i, how))
					if code := c.run(tt.args...); code > 0 && code != 4 {
						t.Errorf("exit code %d\n%s", code, c.log)
					}
					_ = os.Remove(filepath.Join(c.dir, "stop"))
					c.want(0, "", tt.args...)
					tt.check(c, old)
				})
			}
		}
	}
}
