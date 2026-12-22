package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

func configMap(dns, extra string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ConfigNamespace, Name: ConfigName},
		Data: map[string]string{ConfigKey: "apiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\nclusterDNS: [" + dns + "]\n" + extra}}
}

func (h *host) setConfig(cm *corev1.ConfigMap) {
	h.t.Helper()
	if err := h.c.Update(context.Background(), cm); err != nil {
		h.t.Fatal(err)
	}
}

func TestClusterDNSChange(t *testing.T) {
	h := newHost(t, nil, configMap("10.4.0.1", "maxPods: 64\n"))
	h.pass()
	if !strings.Contains(h.config, "- 10.4.0.1") || !strings.Contains(h.config, "maxPods: 64") || h.env != "KUBELET_EXTRA_ARGS=\n" {
		t.Fatalf("config %q, env %q", h.config, h.env)
	}
	h.pass()
	if len(h.restarts) != 1 {
		t.Fatalf("restarts %v with no change", h.restarts)
	}
	h.setConfig(configMap("10.4.0.2", ""))
	h.clk.Step(DefaultInterval)
	h.pass()
	if !strings.Contains(h.config, "- 10.4.0.2") || h.clk.Since(epoch) > 5*time.Minute {
		t.Fatalf("config %q after %s", h.config, h.clk.Since(epoch))
	}
	h.want(oldVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
}

func TestNodeLabelsInConfig(t *testing.T) {
	h := newHost(t, nil, configMap("10.4.0.1", ""))
	h.pass()
	h.setNode(func(n *corev1.Node) {
		n.Labels[edgev1.LabelClusterDNS], n.Labels[edgev1.LabelNodeIP] = "169.254.20.10", "192.168.1.5"
	})
	h.pass()
	if !strings.Contains(h.config, "- 169.254.20.10") || strings.Contains(h.config, "10.4.0.1") || h.env != "KUBELET_EXTRA_ARGS=--node-ip=192.168.1.5\n" {
		t.Fatalf("config %q, env %q", h.config, h.env)
	}
	h.setNode(func(n *corev1.Node) { delete(n.Labels, edgev1.LabelNodeIP); delete(n.Labels, edgev1.LabelClusterDNS) })
	h.pass()
	if !strings.Contains(h.config, "- 10.4.0.1") || h.env != "KUBELET_EXTRA_ARGS=\n" || len(h.restarts) != 3 {
		t.Fatalf("config %q, env %q, restarts %v", h.config, h.env, h.restarts)
	}
}

func TestBadConfigRolledBack(t *testing.T) {
	h := newHost(t, nil, configMap("10.4.0.1", ""))
	h.pass()
	good := h.config
	h.bad["maxPods: -1"] = true
	h.setConfig(configMap("10.4.0.1", "maxPods: -1\n"))
	h.pass()
	if h.config != good {
		t.Fatalf("config %q", h.config)
	}
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonConfigRolledBack, "the previous kubelet-config was restored")
	if versions, _ := filepath.Glob(filepath.Join(h.dir, "etc", "kubelet-config-*")); len(versions) != 1 {
		t.Fatalf("configs %v, want the good one only", versions)
	}
	n := len(h.restarts)
	h.pass()
	if len(h.restarts) != n {
		t.Fatal("a failed config was tried again")
	}
	h.setConfig(configMap("10.4.0.3", ""))
	h.pass()
	h.want(oldVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
}

func TestFailedConfigTriedAgainByANewKubelet(t *testing.T) {
	h := newHost(t, nil, configMap("10.4.0.1", "newField: 1\n"))
	h.bad["newField"] = true
	h.pass()
	if h.config != "" {
		t.Fatal("with no config before, none must be left")
	}
	delete(h.bad, "newField")
	h.setNode(func(n *corev1.Node) { n.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(newTarget) })
	h.pass()
	h.want(newVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
	if !strings.Contains(h.config, "newField") {
		t.Fatal("config not tried by the new kubelet")
	}
}

func TestInvalidConfig(t *testing.T) {
	for _, tc := range []struct {
		data, label, want string
	}{
		{"kind: Pod\n", "", "holds no KubeletConfiguration"},
		{"a: b: c", "", "ConfigMap 2k8s-edge/kubelet-config"},
		{"kind: KubeletConfiguration\n", "dns.local", "edge.2you.io/cluster-dns=dns.local is not an IPv4 address"},
	} {
		cm := configMap("", "")
		cm.Data[ConfigKey] = tc.data
		h := newHost(t, nil, cm)
		h.setNode(func(n *corev1.Node) { n.Labels[edgev1.LabelClusterDNS] = tc.label })
		h.pass()
		h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonConfigInvalid, tc.want)
		if len(h.restarts) != 0 {
			t.Fatal("kubelet restarted")
		}
		h.setConfig(configMap("10.4.0.1", ""))
		h.setNode(func(n *corev1.Node) { delete(n.Labels, edgev1.LabelClusterDNS) })
		h.pass()
		h.want(oldVersions, corev1.ConditionTrue, edgev1.ReasonCurrent, "")
	}
}

func TestInterruptedConfigChange(t *testing.T) {
	h := newHost(t, nil, configMap("10.4.0.1", ""))
	h.pass()
	h.setConfig(configMap("10.4.0.2", ""))
	ctx, cancel := context.WithCancel(t.Context())
	a := h.agent()
	a.Health = healthFunc(func() error { cancel(); return errors.New("starting") })
	if err := a.Reconcile(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("error %v", err)
	}
	h.pass()
	if !strings.Contains(h.config, "- 10.4.0.2") {
		t.Fatalf("config %q", h.config)
	}
	if versions, _ := filepath.Glob(filepath.Join(h.dir, "etc", "kubelet-config-*")); len(versions) != 2 {
		t.Fatalf("configs %v, want the new and the previous", versions)
	}
}

func TestConfigReadError(t *testing.T) {
	// The versions are still reported when the ConfigMap cannot be read.
	h := newHost(t, nil)
	a := h.agent()
	a.Client = interceptor.NewClient(h.c, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
		if _, ok := o.(*corev1.ConfigMap); ok {
			return errors.New("forbidden")
		}
		return c.Get(ctx, k, o, opts...)
	}})
	if err := a.Reconcile(t.Context()); err == nil {
		t.Fatal("no error")
	}
	h.want(oldVersions, corev1.ConditionFalse, edgev1.ReasonInstallFailed, "kubelet config: forbidden")
}

func TestKubeletAddress(t *testing.T) {
	dir := t.TempDir()
	if _, err := KubeletAddress(dir); err == nil {
		t.Error("an address without a config")
	}
	file := KubeletConfigFile(dir)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	for config, want := range map[string]string{"port: 10450\n": "127.0.0.1:10450", "maxPods: 1\n": "127.0.0.1:10250", "port: x\n": ""} {
		if err := os.WriteFile(file, []byte(config), 0o644); err != nil {
			t.Fatal(err)
		}
		if got, err := KubeletAddress(dir); got != want || (err == nil) != (want != "") {
			t.Errorf("%q: %q, %v", config, got, err)
		}
	}
}
