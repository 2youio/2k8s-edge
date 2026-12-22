// Package convert switches nodes between KubeEdge and 2k8s-edge: it makes the Job that does it
// on the node, and keeps the Node's labels and taints in line with the kubelet that runs.
package convert

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

// SettingsName is the ConfigMap, in edgev1.Namespace, with what conversions need to know.
const SettingsName = "convert-settings"

// The keys of the ConfigMap SettingsName; see deploy/kubeedge/README.md.
const (
	keyImage       = "image"
	keyHubURL      = "hub-url"
	keyNodeLabels  = "node-labels"
	keyNodeTaints  = "node-taints"
	keyResolvConf  = "resolv-conf"
	keyPodSigner   = "pod-signer"
	keyHTTPSProxy  = "https-proxy"
	keyNoProxy     = "no-proxy"
	keyReleasesURL = "releases-url"
	keyClientCA    = "client-ca.crt"
	keyRenewCIDRs  = "renew-pod-cidrs"
)

// envOf has the settings that the script gets as they are.
var envOf = map[string]string{keyHubURL: "HUB_URL", keyNodeLabels: "NODE_LABELS", keyNodeTaints: "NODE_TAINTS",
	keyResolvConf: "RESOLV_CONF", keyPodSigner: "POD_SIGNER", keyHTTPSProxy: "HTTPS_PROXY", keyNoProxy: "NO_PROXY", keyReleasesURL: "RELEASES_URL"}

// defaultTaints are those of join.sh.
const defaultTaints = edgev1.LabelEdgeRole + ":NoSchedule"

// Settings are what the ConfigMap says: what a joining node gets from its installer.
type Settings struct {
	image  string
	env    map[string]string
	labels map[string]string
	taints []corev1.Taint
	// RenewPodCIDRs allows a new Node for a node whose podCIDR is not 2k8s-hub's.
	RenewPodCIDRs bool
}

// invalid is a mistake in the settings, which only a person can correct.
type invalid struct{ error }

// IsInvalid reports whether err says that the settings are missing or wrong.
func IsInvalid(err error) bool {
	_, ok := err.(invalid)
	return ok
}

// valueRE is what join.sh takes as a value.
var valueRE = regexp.MustCompile(`^[][A-Za-z0-9._:/,=@%+~-]*$`)

// ReadSettings reads what a mode needs. IsInvalid tells a mistake in it from a failed read.
func ReadSettings(ctx context.Context, c client.Reader, mode edgev1.UpgradeMode) (*Settings, error) {
	where := fmt.Sprintf("ConfigMap %s/%s", edgev1.Namespace, SettingsName)
	var cm corev1.ConfigMap
	err := c.Get(ctx, client.ObjectKey{Namespace: edgev1.Namespace, Name: SettingsName}, &cm)
	if apierrors.IsNotFound(err) {
		return nil, invalid{fmt.Errorf("%s does not exist", where)}
	}
	if apierrors.IsForbidden(err) {
		return nil, invalid{fmt.Errorf("%s: 2k8s-hub needs the rights of deploy/kubeedge: %w", where, err)}
	}
	if err != nil {
		return nil, err
	}
	s, err := parseSettings(cm.Data, mode)
	if err != nil {
		return nil, invalid{fmt.Errorf("%s: %w", where, err)}
	}
	return s, nil
}

// parseSettings reads all settings, or for a revert the image alone: a mistake in what a node
// joins with must not block the way back.
func parseSettings(data map[string]string, mode edgev1.UpgradeMode) (*Settings, error) {
	s := &Settings{image: data[keyImage], env: map[string]string{}}
	if s.image == "" {
		return nil, fmt.Errorf("%s is required", keyImage)
	}
	if mode == edgev1.ModeRevert {
		return s, nil
	}
	for _, k := range slices.Sorted(maps.Keys(data)) {
		env, ok := envOf[k]
		switch {
		case ok:
			s.env[env] = data[k]
		case k == keyClientCA:
			continue
		case k == keyRenewCIDRs:
			if data[k] != "true" && data[k] != "false" {
				return nil, fmt.Errorf("%s must be true or false", k)
			}
			s.RenewPodCIDRs = data[k] == "true"
		case k != keyImage:
			return nil, fmt.Errorf("unknown key %q", k)
		}
		if !valueRE.MatchString(data[k]) {
			return nil, fmt.Errorf("%s has a character that is not allowed", k)
		}
	}
	if !strings.HasPrefix(data[keyHubURL], "wss://") {
		return nil, fmt.Errorf("%s must start with wss://", keyHubURL)
	}
	if _, ok := data[keyNodeTaints]; !ok {
		s.env["NODE_TAINTS"] = defaultTaints
	}
	var err error
	if s.labels, err = labels.ConvertSelectorToLabelsMap(data[keyNodeLabels]); err != nil {
		return nil, fmt.Errorf("%s: %w", keyNodeLabels, err)
	}
	if s.taints, err = parseTaints(s.env["NODE_TAINTS"]); err != nil {
		return nil, fmt.Errorf("%s: %w", keyNodeTaints, err)
	}
	return s, nil
}

// parseTaints reads taints as the kubelet's --register-with-taints has them.
func parseTaints(s string) ([]corev1.Taint, error) {
	var out []corev1.Taint
	for item := range strings.SplitSeq(s, ",") {
		if item == "" {
			continue
		}
		kv, effect, ok := strings.Cut(item, ":")
		k, v, _ := strings.Cut(kv, "=")
		effects := []corev1.TaintEffect{corev1.TaintEffectNoSchedule, corev1.TaintEffectPreferNoSchedule, corev1.TaintEffectNoExecute}
		if !ok || !slices.Contains(effects, corev1.TaintEffect(effect)) || len(validation.IsQualifiedName(k)) > 0 || len(validation.IsValidLabelValue(v)) > 0 {
			return nil, fmt.Errorf("%q is not <key>[=<value>]:<effect>", item)
		}
		out = append(out, corev1.Taint{Key: k, Value: v, Effect: corev1.TaintEffect(effect)})
	}
	return out, nil
}
