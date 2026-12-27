package main

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

func TestFetchFlags(t *testing.T) {
	sums := tunneltest.Write(t, t.TempDir(), "sums", []byte("x"))
	good := []string{fetchCommand, "-kubelet", "v1.34.2", "-kube-api", "0.9.0", "-dir", t.TempDir(), "-sums", sums}
	for want, args := range map[string][]string{
		"--kubelet is required": {fetchCommand},
		"--sums is required":    good[:7],
		"--releases-url":        append(slices.Clone(good), "-releases-url", "http://mirror.example"),
		"the build's sums":      good,
	} {
		if err := run(t.Context(), args); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want %q", err, want)
		}
	}
}

// TestCheckReady waits for a Node of a certain kubelet, through 2k8s-kube-api and without it.
func TestCheckReady(t *testing.T) {
	e := newEdge(t)
	e.join()
	local := append(e.checkArgs(), "-wait-for-node", "-listen", e.arg("-listen"), "-pki-dir", e.arg("-pki-dir"))
	direct := append(e.checkArgs(), "-wait-for-node", "-direct", "-apiserver-ca", e.arg("-apiserver-ca"))
	node := func(version, agent string, ready corev1.ConditionStatus) {
		e.api.Put(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge-1", Labels: map[string]string{edgev1.LabelEdgeAgent: agent}}, Status: corev1.NodeStatus{
			NodeInfo:   corev1.NodeSystemInfo{KubeletVersion: version},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready, Message: "no CNI config"}}}})
	}
	check := func(args []string, timeout, pattern, want string) {
		t.Helper()
		err := run(t.Context(), slices.Concat(args, []string{"-timeout", timeout, "-ready-as", pattern}))
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%v, want %q", err, want)
		}
	}
	const old, pattern = "v1.33.0-kubeedge-v1.20.0", "*-kubeedge-*"
	const ours = edgev1.EdgeAgent2k8sEdge
	node("v1.34.2", ours, corev1.ConditionTrue)
	check(direct, "3s", pattern, "still reports the kubelet v1.34.2")
	node(old, ours, corev1.ConditionTrue)
	check(direct, "3s", pattern, "node.sh kubeedge has not run")
	node(old, "", corev1.ConditionFalse)
	check(direct, "3s", pattern, "not Ready: no CNI config")
	node(old, "", corev1.ConditionTrue)
	check(direct, "10s", pattern, "")
	check(direct, "10s", "[", "syntax error")
	check(e.checkArgs(), "3s", pattern, "need --wait-for-node")

	e.start()
	check(local, "3s", "v1.34.2", "still reports the kubelet "+old)
	node("v1.34.2", "", corev1.ConditionTrue)
	check(local, "3s", "v1.34.2", "node.sh 2k8s-edge has not run")
	node("v1.34.2", ours, corev1.ConditionTrue)
	check(local, "10s", "v1.34.2", "")
}

// TestConvertScriptUsesKnownFlags parses the flags that convert.sh passes.
func TestConvertScriptUsesKnownFlags(t *testing.T) {
	b, err := os.ReadFile("../../deploy/kubeedge/convert.sh")
	if err != nil {
		t.Fatal(err)
	}
	flag := regexp.MustCompile(` "?--([a-z-]+)(=?)`)
	calls := 0
	for l := range strings.Lines(strings.ReplaceAll(string(b), "\\\n", "")) {
		m := regexp.MustCompile(`"\$(?:kube_api|files/2k8s-kube-api)" (check|fetch) .*`).FindStringSubmatch(l)
		if m == nil {
			continue
		}
		calls++
		args := []string{m[1]}
		for _, f := range flag.FindAllStringSubmatch(strings.ReplaceAll(m[0], ":+\"", " \""), -1) {
			if f[2] != "" {
				f[2] = "=1s"
			}
			args = append(args, "-"+f[1]+f[2])
		}
		if err := run(t.Context(), append(args, "-bogus")); err == nil || !strings.Contains(err.Error(), "bogus") || len(args) < 4 {
			t.Errorf("%q: %v", args, err)
		}
	}
	if calls != 4 {
		t.Errorf("found %d calls", calls)
	}
}

func TestCheckOfflineWrites(t *testing.T) {
	dir := t.TempDir()
	for file, want := range map[string]string{
		"../../deploy/node/offline-writes.yaml":                    "",
		tunneltest.Write(t, dir, "empty", nil):                     "",
		tunneltest.Write(t, dir, "bad", []byte("enabled: [none]")): "not among the presets",
		dir + "/missing": "no such file",
	} {
		err := run(t.Context(), []string{checkFileCommand, file})
		if (err == nil) != (want == "") || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", file, err, want)
		}
	}
	if err := run(t.Context(), []string{checkFileCommand}); err == nil {
		t.Error("no file given")
	}
}
