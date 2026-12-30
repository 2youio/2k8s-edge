package manifests

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	flowcontrolv1 "k8s.io/api/flowcontrol/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/apitest"
)

const deploy = "../../deploy"

const image = "ghcr.io/x/2k8s-hub:1.2.3@sha256:0"

func TestWrite(t *testing.T) {
	dir := t.TempDir()
	if err := Write(deploy, dir, "1.2.3", image); err != nil {
		t.Fatal(err)
	}
	files, _ := os.ReadDir(dir)
	var names []string
	for _, f := range files {
		names = append(names, f.Name())
	}
	if want := []string{"2k8s-edge-calico.yaml", "2k8s-edge-daemonsets.yaml", "2k8s-edge-deploy-1.2.3.tar.gz", "2k8s-edge-kubeedge.yaml", "2k8s-edge.yaml"}; !slices.Equal(names, want) {
		t.Fatalf("%v, want %v", names, want)
	}
	core, _ := os.ReadFile(filepath.Join(dir, "2k8s-edge.yaml"))
	if got := strings.Count(string(core), "image: "+image+"\n"); got != 2 || strings.Count(string(core), "image: ") != got {
		t.Errorf("%d containers have the hub's image, want all of 2", got)
	}
	checkEdge(t, filepath.Join(dir, "2k8s-edge-daemonsets.yaml"))
	for _, name := range names {
		if strings.HasSuffix(name, ".yaml") {
			var exist []string
			if name == "2k8s-edge-kubeedge.yaml" || name == "2k8s-edge-calico.yaml" { // on top of the other; to delete it must not delete the Namespace
				exist = append(exist, "2k8s-edge")
			}
			checkApplies(t, filepath.Join(dir, name), exist...)
		}
	}

	// The same bytes twice, and what a host needs.
	a, err := archive(os.DirFS(deploy), "x")
	b, _ := archive(os.DirFS(deploy), "x")
	if err != nil || !bytes.Equal(a, b) {
		t.Errorf("not the same twice: %v", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(a))
	if err != nil {
		t.Fatal(err)
	}
	modes := map[string]int64{}
	for r := tar.NewReader(gz); ; {
		h, err := r.Next()
		if err != nil {
			break
		}
		modes[h.Name] = h.Mode
	}
	if modes["x/node/join.sh"] != 0o755 || modes["x/scripts/upgrade-node.sh"] != 0o755 || modes["x/kubeedge/node.sh"] != 0o755 || modes["x/kubeedge/convert.sh"] != 0o755 || modes["x/keep-off-edge.yaml"] != 0o644 || modes["x/node/node_test.go"] != 0 {
		t.Errorf("archive %v", modes)
	}
}

// checkApplies: kubectl creates the objects in the order of the file, on every version.
func checkApplies(t *testing.T, path string, exist ...string) {
	t.Helper()
	exist = append(exist, "", "default", "kube-system")
	for _, o := range apitest.Decode(t, path) {
		kind, m := o.GetObjectKind().GroupVersionKind().Kind, o.(metav1.Object)
		if !slices.Contains(exist, m.GetNamespace()) {
			t.Errorf("%s: %s %s comes before its Namespace", path, kind, m.GetName())
		}
		switch o.(type) {
		case *corev1.Namespace:
			exist = append(exist, m.GetName())
		case *corev1.Service: // before Kubernetes 1.36 its name may not start with a digit
			if errs := validation.IsDNS1035Label(m.GetName()); len(errs) > 0 {
				t.Errorf("%s: Service %s: %v", path, m.GetName(), errs)
			}
		}
	}
}

// What an edge node runs may read, not write, and none of it Secrets: whoever takes the node over has it.
func checkEdge(t *testing.T, path string) {
	t.Helper()
	n := 0
	for _, o := range apitest.Decode(t, path) {
		switch o := o.(type) {
		case *rbacv1.ClusterRole:
			for _, r := range o.Rules {
				for _, v := range r.Verbs {
					if !slices.Contains([]string{"get", "list", "watch"}, v) {
						t.Errorf("%s may %s %v", o.Name, v, r.Resources)
					}
				}
				if slices.Contains(r.Resources, "secrets") || slices.Contains(r.Resources, "*") {
					t.Errorf("%s may read %v", o.Name, r.Resources)
				}
			}
		case *flowcontrolv1.FlowSchema, *flowcontrolv1.PriorityLevelConfiguration:
			if ns := o.(metav1.Object).GetNamespace(); ns != "" {
				t.Errorf("%T in namespace %s", o, ns)
			}
		case *appsv1.DaemonSet:
			n++
			pod := o.Spec.Template.Spec
			if !pod.HostNetwork || pod.NodeSelector[edgev1.LabelEdgeAgent] != edgev1.EdgeAgent2k8sEdge || pod.Tolerations[0].Operator != corev1.TolerationOpExists {
				t.Errorf("%s would not run on every edge node, or on others: %+v", o.Name, pod)
			}
		}
	}
	if n != 3 {
		t.Errorf("%d DaemonSets", n)
	}
}

// Distributions are named in the docs, not in what every cluster gets, but for one label.
func TestNoDistribution(t *testing.T) {
	distro := regexp.MustCompile(`(?i)microk8s|/var/snap|16443|rancher|k3s`)
	for _, dir := range []string{"../../cmd", "../../internal", deploy + "/hub", deploy + "/node", deploy + "/edge", deploy + "/kubeedge", deploy + "/calico"} {
		if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || strings.HasSuffix(p, "_test.go") || strings.HasSuffix(p, ".md") {
				return err
			}
			b, err := os.ReadFile(p)
			b = bytes.ReplaceAll(b, []byte("node.kubernetes.io/microk8s-controlplane"), nil)
			if m := distro.Find(b); m != nil {
				t.Errorf("%s names %s", p, m)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}
