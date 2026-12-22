package agent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/atomicfile"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// The ConfigMap with the KubeletConfiguration of every 2k8s-edge node.
const (
	ConfigNamespace = edgev1.Namespace
	ConfigName      = edgev1.KubeletConfigName
	// ConfigKey is the key of the KubeletConfiguration, as in kubeadm's ConfigMap.
	ConfigKey = edgev1.KubeletConfigKey
)

// The files of a KubeletConfig version. The kubelet's unit reads them through the link:
// --config=<Dir>/etc/kubelet-config/config.yaml, EnvironmentFile=<Dir>/etc/kubelet-config/env.
const (
	configFile = "config.yaml"
	envFile    = "env"
	// ArgsVariable holds the kubelet's flags for the node.
	ArgsVariable = "KUBELET_EXTRA_ARGS"
)

// configFailure is a config that a kubelet did not take; another kubelet may.
type configFailure struct {
	Digest  string `json:"digest,omitempty"`
	Kubelet string `json:"kubelet,omitempty"`
	verdict
}

// applyConfig renders the kubelet's config for the node and, when it changed, restarts the
// kubelet with it. A config that fails is remembered in st.ConfigFailure.
func (a *Agent) applyConfig(ctx context.Context, n *corev1.Node, st *state) error {
	var cm corev1.ConfigMap
	err := a.Client.Get(ctx, client.ObjectKey{Namespace: ConfigNamespace, Name: ConfigName}, &cm)
	if apierrors.IsNotFound(err) {
		return a.setConfigFailure(st, nil) // there is none yet: keep the config of the join
	}
	if err != nil {
		return err
	}
	files, err := render(cm.Data[ConfigKey], n.Labels)
	if err != nil {
		return a.setConfigFailure(st, &configFailure{verdict: verdict{edgev1.ReasonConfigInvalid, err.Error()}})
	}
	kubelet, err := a.linked(Kubelet)
	if err != nil {
		return err
	}
	digest := files.digest()
	if f := st.ConfigFailure; f != nil && f.Digest == digest && f.Kubelet == kubelet {
		return nil
	}
	current, err := a.linked(KubeletConfig)
	if err != nil {
		return err
	}
	if current != digest {
		dir := a.path(KubeletConfig, digest)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		for name, b := range files {
			if err := atomicfile.Write(filepath.Join(dir, name), b, 0o644); err != nil {
				return err
			}
		}
		failed, err := a.switchKubelet(ctx, st, KubeletConfig, digest)
		if err != nil {
			return err
		}
		if failed != "" {
			err := a.setConfigFailure(st, &configFailure{digest, kubelet, verdict{edgev1.ReasonConfigRolledBack, failed}})
			if err == nil {
				a.prune(ctx, KubeletConfig, "")
			}
			return err
		}
	}
	return a.setConfigFailure(st, nil)
}

func (a *Agent) setConfigFailure(st *state, f *configFailure) error {
	if ptr.Equal(st.ConfigFailure, f) {
		return nil
	}
	st.ConfigFailure = f
	return a.saveState(st)
}

type configFiles map[string][]byte

func (f configFiles) digest() string {
	h := sha256.New()
	for _, name := range []string{configFile, envFile} {
		fmt.Fprintf(h, "%s %d\n%s", name, len(f[name]), f[name])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// render returns the kubelet's config and environment files for a node with the labels.
func render(config string, labels map[string]string) (configFiles, error) {
	var c map[string]any
	if err := yaml.Unmarshal([]byte(config), &c); err != nil {
		return nil, fmt.Errorf("ConfigMap %s/%s: %w", ConfigNamespace, ConfigName, err)
	}
	if c["kind"] != "KubeletConfiguration" {
		return nil, fmt.Errorf("ConfigMap %s/%s: key %q holds no KubeletConfiguration", ConfigNamespace, ConfigName, ConfigKey)
	}
	dns, err := addressLabel(labels, edgev1.LabelClusterDNS)
	if err != nil {
		return nil, err
	}
	if dns != "" {
		c["clusterDNS"] = []string{dns}
	}
	ip, err := addressLabel(labels, edgev1.LabelNodeIP)
	if err != nil {
		return nil, err
	}
	if ip != "" {
		ip = "--node-ip=" + ip
	}
	b, err := yaml.Marshal(c)
	if err != nil {
		return nil, err
	}
	return configFiles{configFile: b, envFile: []byte(ArgsVariable + "=" + ip + "\n")}, nil
}

// KubeletAddress is where the kubelet with the applied config of the agent's directory dir listens
// on this host.
func KubeletAddress(dir string) (string, error) {
	file := KubeletConfigFile(dir)
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	var c struct {
		Port uint16 `json:"port"`
	}
	if err := yaml.Unmarshal(b, &c); err != nil {
		return "", fmt.Errorf("%s: %w", file, err)
	}
	return fmt.Sprintf("127.0.0.1:%d", cmp.Or(c.Port, nodes.DefaultKubeletPort)), nil
}

func addressLabel(labels map[string]string, key string) (string, error) {
	v := labels[key]
	if v == "" {
		return "", nil
	}
	if a, err := netip.ParseAddr(v); err != nil || !a.Is4() {
		return "", fmt.Errorf("node label %s=%s is not an IPv4 address", key, v)
	}
	return v, nil
}
