package main

import (
	"flag"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/apitest"
	"github.com/2youio/2k8s-edge/internal/manifests"
	"github.com/2youio/2k8s-edge/internal/redirect"
)

const deploy = "../../deploy"

func preset(t *testing.T, name string) (*appsv1.DaemonSet, *corev1.Service) {
	t.Helper()
	b, err := manifests.Render(deploy, "presets/"+name)
	if err != nil {
		t.Fatal(err)
	}
	var ds *appsv1.DaemonSet
	var svc *corev1.Service
	for _, o := range apitest.DecodeBytes(t, name, b) {
		switch o := o.(type) {
		case *appsv1.DaemonSet:
			ds = o
		case *corev1.Service:
			svc = o
		}
	}
	return ds, svc
}

func TestPresets(t *testing.T) {
	presets, err := manifests.Presets(deploy)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range presets {
		t.Run(name, func(t *testing.T) {
			ds, svc := preset(t, name)
			pod := ds.Spec.Template.Spec
			hubC := pod.Containers[0]
			if !pod.HostNetwork || *pod.TerminationGracePeriodSeconds < 65 {
				t.Errorf("host network %v, grace %d s for a 60 s drain", pod.HostNetwork, *pod.TerminationGracePeriodSeconds)
			}
			if i := slices.IndexFunc(hubC.Env, func(e corev1.EnvVar) bool { return e.Name == "GOMEMLIMIT" }); i < 0 ||
				hubC.Env[i].Value != "900MiB" || hubC.Resources.Limits.Memory().String() != "1Gi" {
				t.Errorf("GOMEMLIMIT must stay below the memory limit: %+v, %+v", hubC.Env, hubC.Resources.Limits)
			}
			if svc.Name != "2k8s-hub-peers" || svc.Spec.ClusterIP != corev1.ClusterIPNone || svc.Namespace != ds.Namespace ||
				!labels.SelectorFromSet(svc.Spec.Selector).Matches(labels.Set(ds.Spec.Template.Labels)) {
				t.Errorf("peer Service %+v", svc)
			}
			// It stays off the edge nodes, those too that the hub has not labelled yet, and runs
			// only beside an apiserver.
			terms := pod.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
			var not, on []string
			for _, e := range terms[0].MatchExpressions {
				if e.Operator == corev1.NodeSelectorOpDoesNotExist {
					not = append(not, e.Key)
				} else {
					on = append(on, e.Key)
				}
			}
			if want := []string{edgev1.LabelEdgeRole, edgev1.LabelEdgeAgent}; !slices.Equal(not, want) || len(on) != 1 || len(terms) != 1 {
				t.Errorf("on nodes with %v, not on nodes with %v, want %v", on, not, want)
			}
			// The hub takes the flags; what stops it is the kubeconfig.
			t.Setenv("NODE_NAME", "a")
			if err := run(t.Context(), append(slices.Clone(hubC.Args), "-tunnel-names", "hub", "-kubeconfig", "missing")); err == nil || !strings.Contains(err.Error(), "missing") {
				t.Errorf("args %v: %v", hubC.Args, err)
			}
			if c := hubC.SecurityContext.Capabilities; len(c.Add) > 0 || !slices.Equal(c.Drop, []corev1.Capability{"ALL"}) || !*pod.SecurityContext.RunAsNonRoot {
				t.Errorf("the hub has rights on the host: %+v", hubC.SecurityContext)
			}
			if len(pod.InitContainers) > 0 {
				checkRedirect(t, pod)
			} else {
				checkSocket(t, pod, name)
			}
		})
	}
}

// checkRedirect: the redirect and the hub agree, and the redirect outlives the hub.
func checkRedirect(t *testing.T, pod corev1.PodSpec) {
	t.Helper()
	config := func(args []string) redirect.Config {
		var c redirect.Config
		fs := flag.NewFlagSet("", flag.ContinueOnError)
		virtualFlags(fs, &c)
		args = slices.DeleteFunc(slices.Clone(args), func(a string) bool {
			return !strings.HasPrefix(a, "--virtual-")
		})
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		if !c.Range.IsValid() {
			t.Fatalf("no range in %q", args)
		}
		return c
	}
	c := pod.InitContainers[0]
	if ptr.Deref(c.RestartPolicy, "") != corev1.ContainerRestartPolicyAlways || c.Args[0] != "redirect" || c.Image != pod.Containers[0].Image {
		t.Errorf("redirect %+v", c)
	}
	if a, b := config(c.Args[1:]), config(pod.Containers[0].Args); a != b {
		t.Errorf("the redirect has %+v, the hub %+v", a, b)
	}
	if caps := c.SecurityContext.Capabilities; !slices.Equal(caps.Add, []corev1.Capability{"NET_ADMIN"}) || !slices.Equal(caps.Drop, []corev1.Capability{"ALL"}) {
		t.Errorf("capabilities %+v", caps)
	}
}

// checkSocket: the apiserver opens the hub's socket at its path on the host.
func checkSocket(t *testing.T, pod corev1.PodSpec, name string) {
	t.Helper()
	var socket string
	for _, a := range pod.Containers[0].Args {
		if s, ok := strings.CutPrefix(a, "--egress-socket="); ok {
			socket = s
		}
	}
	m := pod.Containers[0].VolumeMounts[0]
	if m.MountPath != path.Dir(socket) || pod.Volumes[0].Name != m.Name {
		t.Errorf("%s is not in a volume: %+v", socket, m)
	}
	b, err := os.ReadFile(filepath.Join(deploy, "presets", name, "egress-selector.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "udsName: " + path.Join(pod.Volumes[0].HostPath.Path, path.Base(socket)) + "\n"; !strings.Contains(string(b), want) {
		t.Errorf("egress-selector.yaml has no %q", want)
	}
}
