package main

import (
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/apitest"
	"github.com/2youio/2k8s-edge/internal/manifests"
)

const deploy = "../../deploy"

func TestManifest(t *testing.T) {
	b, err := manifests.Render(deploy, "hub")
	if err != nil {
		t.Fatal(err)
	}
	var ds *appsv1.DaemonSet
	var svc *corev1.Service
	for _, o := range apitest.DecodeBytes(t, "hub", b) {
		switch o := o.(type) {
		case *appsv1.DaemonSet:
			ds = o
		case *corev1.Service:
			svc = o
		}
	}
	pod := ds.Spec.Template.Spec
	hubC := pod.Containers[0]
	if !pod.HostNetwork || *pod.TerminationGracePeriodSeconds < 65 {
		t.Errorf("host network %v, grace %d s for a 60 s drain", pod.HostNetwork, *pod.TerminationGracePeriodSeconds)
	}
	if i := slices.IndexFunc(hubC.Env, func(e corev1.EnvVar) bool { return e.Name == "GOMEMLIMIT" }); i < 0 ||
		hubC.Env[i].Value != "900MiB" || hubC.Resources.Limits.Memory().String() != "1Gi" {
		t.Errorf("GOMEMLIMIT must stay below the memory limit: %+v, %+v", hubC.Env, hubC.Resources.Limits)
	}
	if svc.Name != "edge-hub-peers" || svc.Spec.ClusterIP != corev1.ClusterIPNone || svc.Namespace != ds.Namespace ||
		!labels.SelectorFromSet(svc.Spec.Selector).Matches(labels.Set(ds.Spec.Template.Labels)) {
		t.Errorf("peer Service %+v", svc)
	}
	checkPlace(t, pod)
	// The hub takes the flags; what stops it is the kubeconfig.
	t.Setenv("NODE_NAME", "a")
	if err := run(t.Context(), append(slices.Clone(hubC.Args), "-tunnel-names", "hub", "-kubeconfig", "missing")); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("args %v: %v", hubC.Args, err)
	}
	if c := hubC.SecurityContext.Capabilities; len(c.Add) > 0 || !slices.Equal(c.Drop, []corev1.Capability{"ALL"}) || !*pod.SecurityContext.RunAsNonRoot {
		t.Errorf("the hub has rights on the host: %+v", hubC.SecurityContext)
	}
	checkRedirect(t, pod)
	checkSockets(t, pod)
}

// checkSockets: the hub gets its connections to pods from the redirect, with the same ranges.
func checkSockets(t *testing.T, pod corev1.PodSpec) {
	t.Helper()
	hubC, redirectC := pod.Containers[0], pod.InitContainers[0]
	ranges := func(c corev1.Container) *corev1.EnvVarSource {
		i := slices.IndexFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == "POD_RANGES" })
		if i < 0 {
			t.Fatalf("%s has no POD_RANGES", c.Name)
		}
		return c.Env[i].ValueFrom
	}
	if a, b := ranges(hubC), ranges(redirectC); !equality.Semantic.DeepEqual(a, b) || !*a.ConfigMapKeyRef.Optional {
		t.Errorf("ranges %+v, %+v", a, b)
	}
	socket := filepath.Dir(podFlags(flag.NewFlagSet("", flag.ContinueOnError)).Socket)
	for _, c := range []corev1.Container{hubC, redirectC} {
		if len(c.VolumeMounts) != 1 || c.VolumeMounts[0].MountPath != socket || c.VolumeMounts[0].Name != pod.Volumes[0].Name {
			t.Errorf("%s does not have %s: %+v", c.Name, socket, c.VolumeMounts)
		}
	}
	if pod.Volumes[0].EmptyDir == nil || *pod.SecurityContext.FSGroup != *pod.SecurityContext.RunAsGroup {
		t.Errorf("the hub cannot use the socket: %+v", pod.SecurityContext)
	}
}

// checkPlace: the hub runs beside every apiserver, and not on edge nodes, those too that it has
// not labelled yet.
func checkPlace(t *testing.T, pod corev1.PodSpec) {
	t.Helper()
	runs := func(on map[string]string) bool { // on one that a term matches wholly
		return slices.ContainsFunc(pod.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms, func(term corev1.NodeSelectorTerm) bool {
			return !slices.ContainsFunc(term.MatchExpressions, func(e corev1.NodeSelectorRequirement) bool {
				_, has := on[e.Key]
				return e.Operator != map[bool]corev1.NodeSelectorOperator{true: corev1.NodeSelectorOpExists, false: corev1.NodeSelectorOpDoesNotExist}[has]
			})
		})
	}
	for _, controlPlane := range []string{"node-role.kubernetes.io/control-plane", "node.kubernetes.io/microk8s-controlplane", ""} {
		for _, edge := range []string{"", edgev1.LabelEdgeRole, edgev1.LabelEdgeAgent} {
			on := map[string]string{controlPlane: "", edge: ""}
			delete(on, "")
			if got := runs(on); got != (controlPlane != "" && edge == "") {
				t.Errorf("runs on a node with %v: %v", on, got)
			}
		}
	}
}

// checkRedirect: the redirect, the hub and the kubelets agree, and the redirect outlives the hub.
func checkRedirect(t *testing.T, pod corev1.PodSpec) {
	t.Helper()
	c := pod.InitContainers[0]
	if ptr.Deref(c.RestartPolicy, "") != corev1.ContainerRestartPolicyAlways || c.Args[0] != "redirect" || c.Image != pod.Containers[0].Image {
		t.Errorf("redirect %+v", c)
	}
	for _, a := range append(slices.Clone(c.Args), pod.Containers[0].Args...) {
		if strings.Contains(a, "-port") {
			t.Errorf("%s: both containers and the kubelets are to have the default", a)
		}
	}
	if caps := c.SecurityContext.Capabilities; !slices.Equal(caps.Add, []corev1.Capability{"NET_ADMIN"}) || !slices.Equal(caps.Drop, []corev1.Capability{"ALL"}) {
		t.Errorf("capabilities %+v", caps)
	}
	file, err := os.ReadFile(filepath.Join(deploy, "node", "kubelet-config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var kubelet struct{ Port uint16 }
	if err := yaml.Unmarshal(file, &kubelet); err != nil || kubelet.Port != edgev1.KubeletPort {
		t.Errorf("the kubelets' port is %d, the redirect's %d: %v", kubelet.Port, edgev1.KubeletPort, err)
	}
}
