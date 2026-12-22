package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

// The ConfigMap with the KubeletConfiguration of every 2k8s-edge node.
const (
	ConfigNamespace = "2k8s-edge"
	ConfigName      = "kubelet-config"
	// ConfigKey is the key of the KubeletConfiguration, as in kubeadm's ConfigMap.
	ConfigKey = "kubelet"
)

// The files the kubelet's unit reads, in Agent.Dir: --config and EnvironmentFile.
const (
	kubeletConfigFile = "kubelet-config.yaml"
	kubeletEnvFile    = "kubelet.env"
)

// configPending marks a pending config; it is not a component to install.
const configPending Component = "kubelet-config"

type configFailure struct {
	Digest string `json:"digest"`
	verdict
}

// asVerdict returns the failure as the condition says it; nil when there is none.
func (f *configFailure) asVerdict() *verdict {
	if f == nil {
		return nil
	}
	return &f.verdict
}

// applyConfig renders the kubelet's config for the node and, when it changed, restarts the
// kubelet with it. A config that fails is remembered in st.ConfigFailure.
func (a *Agent) applyConfig(ctx context.Context, n *corev1.Node, st *state) error {
	var cm corev1.ConfigMap
	err := a.Client.Get(ctx, client.ObjectKey{Namespace: ConfigNamespace, Name: ConfigName}, &cm)
	if apierrors.IsNotFound(err) {
		return nil // the core install has not made it yet: keep the installer's config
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
	digest := files.digest(kubelet) // a newer kubelet may take a config that failed
	if f := st.ConfigFailure; f != nil && f.Digest == digest {
		return nil
	}
	same, err := a.sameFiles(files)
	if err != nil {
		return err
	}
	if same {
		return a.setConfigFailure(st, nil)
	}
	for name := range files {
		if err := a.backup(name); err != nil {
			return err
		}
	}
	st.Pending = &pending{Component: configPending, Digest: digest}
	if err := a.saveState(st); err != nil {
		return err
	}
	for name, b := range files {
		if err := writeFile(filepath.Join(a.Dir, name), b, 0o644); err != nil {
			return err
		}
	}
	if err := a.Systemd.Restart(ctx, unit(Kubelet)); err != nil {
		return a.rollbackConfig(ctx, st, err)
	}
	return a.settleConfig(ctx, st)
}

func (a *Agent) settleConfig(ctx context.Context, st *state) error {
	if err := a.waitHealthy(ctx, Kubelet); ctx.Err() != nil {
		return ctx.Err()
	} else if err != nil {
		return a.rollbackConfig(ctx, st, err)
	}
	st.Pending, st.ConfigFailure = nil, nil
	return a.saveState(st)
}

// undoConfig puts back the files of a change that was interrupted; it is then made again.
func (a *Agent) undoConfig(ctx context.Context, st *state) error {
	if err := a.restoreFiles(); err != nil {
		return err
	}
	if err := a.Systemd.Restart(ctx, unit(Kubelet)); err != nil {
		return err
	}
	st.Pending = nil
	return a.saveState(st)
}

func (a *Agent) restoreFiles() error {
	return errors.Join(a.restore(kubeletConfigFile), a.restore(kubeletEnvFile))
}

func (a *Agent) rollbackConfig(ctx context.Context, st *state, cause error) error {
	if err := a.restoreFiles(); err != nil {
		return err
	}
	msg := fmt.Sprintf("kubelet config: %v; the previous one was restored", cause)
	err := a.Systemd.Restart(ctx, unit(Kubelet))
	if err == nil {
		err = a.waitHealthy(ctx, Kubelet)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		msg += fmt.Sprintf(", and is not healthy either: %v", err)
	}
	st.ConfigFailure = &configFailure{Digest: st.Pending.Digest, verdict: verdict{edgev1.ReasonConfigRolledBack, msg}}
	st.Pending = nil
	return a.saveState(st)
}

func (a *Agent) setConfigFailure(st *state, f *configFailure) error {
	if (f == nil && st.ConfigFailure == nil) || (f != nil && st.ConfigFailure != nil && *f == *st.ConfigFailure) {
		return nil
	}
	st.ConfigFailure = f
	return a.saveState(st)
}

type configFiles map[string][]byte

func (f configFiles) digest(kubelet string) string {
	h := sha256.New()
	fmt.Fprintf(h, "kubelet %s\n", kubelet)
	for _, name := range []string{kubeletConfigFile, kubeletEnvFile} {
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
	args := ""
	if ip != "" {
		args = "--node-ip=" + ip
	}
	b, err := yaml.Marshal(c)
	if err != nil {
		return nil, err
	}
	return configFiles{kubeletConfigFile: b, kubeletEnvFile: []byte("KUBELET_EXTRA_ARGS=" + args + "\n")}, nil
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

func (a *Agent) sameFiles(files configFiles) (bool, error) {
	for name, want := range files {
		have, err := os.ReadFile(filepath.Join(a.Dir, name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		if err != nil || !bytes.Equal(have, want) {
			return false, nil
		}
	}
	return true, nil
}

// backup copies a config file beside itself; with no file, it leaves no copy.
func (a *Agent) backup(name string) error {
	path := filepath.Join(a.Dir, name)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return removeFile(path + ".prev")
	}
	if err != nil {
		return err
	}
	return writeFile(path+".prev", b, 0o644)
}

// restore undoes a config change from the copy backup made.
func (a *Agent) restore(name string) error {
	path := filepath.Join(a.Dir, name)
	b, err := os.ReadFile(path + ".prev")
	if errors.Is(err, fs.ErrNotExist) {
		return removeFile(path)
	}
	if err != nil {
		return err
	}
	return writeFile(path, b, 0o644)
}

func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
