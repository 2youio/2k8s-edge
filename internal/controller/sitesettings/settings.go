// Package sitesettings reads the settings of all Sites: the ConfigMap site-settings.
package sitesettings

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

// Calico is the value of pools with which 2k8s-hub makes an IPPool for each Site.
const Calico = "calico"

// Calico takes these prefix lengths as the blockSize of an IPv4 pool.
const (
	MinBlockSize int32 = 20
	MaxBlockSize int32 = 32
)

// Settings are those of all Sites.
type Settings struct {
	// Pools says that 2k8s-hub makes an IPPool for each Site. It is true too when Invalid is set, so
	// that nobody gives podCIDRs from ranges that may be those of pools.
	Pools bool
	// Invalid says why the ConfigMap cannot be used; then the rest is not set.
	Invalid string
	// PodCIDR is the range with those of all sites; the zero Prefix if there is none.
	PodCIDR  netip.Prefix
	Reserved []netip.Prefix
	// PodCIDRMaskSize is the length of a range that 2k8s-hub chooses, NodeCIDRMaskSize the blockSize.
	PodCIDRMaskSize, NodeCIDRMaskSize int32
	IPPool                            IPPool
}

// IPPool has further fields of each IPPool. Those that are not set are left as they are.
type IPPool struct {
	VXLANMode        string `json:"vxlanMode,omitempty"`
	IPIPMode         string `json:"ipipMode,omitempty"`
	NATOutgoing      *bool  `json:"natOutgoing,omitempty"`
	DisableBGPExport *bool  `json:"disableBGPExport,omitempty"`
}

type file struct {
	Pools            string   `json:"pools"`
	PodCIDR          string   `json:"podCIDR"`
	ReservedCIDRs    []string `json:"reservedCIDRs"`
	PodCIDRMaskSize  *int32   `json:"podCIDRMaskSize"`
	NodeCIDRMaskSize *int32   `json:"nodeCIDRMaskSize"`
	IPPool           IPPool   `json:"ipPool"`
}

// Parse reads the data of the ConfigMap, strictly: an unknown field is an error.
func Parse(data map[string]string) (Settings, error) {
	for key := range data {
		if key != edgev1.SiteSettingsKey {
			return Settings{}, fmt.Errorf("unknown key %q, want %s", key, edgev1.SiteSettingsKey)
		}
	}
	var f file
	if err := yaml.UnmarshalStrict([]byte(data[edgev1.SiteSettingsKey]), &f); err != nil {
		return Settings{}, err
	}
	s := Settings{Pools: f.Pools == Calico, PodCIDRMaskSize: edgev1.DefaultPodCIDRMaskSize,
		NodeCIDRMaskSize: edgev1.DefaultNodeCIDRMaskSize, IPPool: f.IPPool}
	var errs []error
	if f.Pools != "" && f.Pools != Calico {
		errs = append(errs, fmt.Errorf("pools: %q is not %s", f.Pools, Calico))
	}
	var err error
	if f.PodCIDR != "" {
		if s.PodCIDR, err = parseRange(f.PodCIDR); err != nil {
			errs = append(errs, fmt.Errorf("podCIDR: %w", err))
		}
	}
	for _, r := range f.ReservedCIDRs {
		p, err := parseRange(r)
		if err != nil {
			errs = append(errs, fmt.Errorf("reservedCIDRs: %w", err))
		}
		s.Reserved = append(s.Reserved, p)
	}
	for _, v := range []struct {
		name     string
		from     *int32
		to       *int32
		min, max int32
	}{
		{"podCIDRMaskSize", f.PodCIDRMaskSize, &s.PodCIDRMaskSize, 8, 30}, // as in a Site
		{"nodeCIDRMaskSize", f.NodeCIDRMaskSize, &s.NodeCIDRMaskSize, MinBlockSize, 30},
	} {
		if v.from == nil {
			continue
		}
		if *v.to = *v.from; *v.from < v.min || *v.from > v.max {
			errs = append(errs, fmt.Errorf("%s: %d is not from %d to %d", v.name, *v.from, v.min, v.max))
		}
	}
	if s.PodCIDR.IsValid() && s.PodCIDR.Bits() > int(s.PodCIDRMaskSize) {
		errs = append(errs, fmt.Errorf("podCIDRMaskSize: a /%d does not fit into the podCIDR %s", s.PodCIDRMaskSize, s.PodCIDR))
	}
	if s.NodeCIDRMaskSize < s.PodCIDRMaskSize {
		errs = append(errs, fmt.Errorf("nodeCIDRMaskSize: a /%d does not fit into a range of /%d", s.NodeCIDRMaskSize, s.PodCIDRMaskSize))
	}
	errs = append(errs, f.IPPool.check())
	return s, errors.Join(errs...)
}

func (p IPPool) check() error {
	modes := []string{"", "Always", "CrossSubnet", "Never"}
	if !slices.Contains(modes, p.VXLANMode) {
		return fmt.Errorf("ipPool.vxlanMode: %q is not one of %q", p.VXLANMode, modes[1:])
	}
	if !slices.Contains(modes, p.IPIPMode) {
		return fmt.Errorf("ipPool.ipipMode: %q is not one of %q", p.IPIPMode, modes[1:])
	}
	if on := func(mode string) bool { return mode != "" && mode != "Never" }; on(p.VXLANMode) && on(p.IPIPMode) {
		return errors.New("ipPool: vxlanMode and ipipMode cannot both be used")
	}
	return nil
}

// parseRange is strict about host bits: they are more often a typo than meant.
func parseRange(s string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(s)
	if err != nil || !p.Addr().Is4() || p != p.Masked() {
		return netip.Prefix{}, fmt.Errorf("%q is not an IPv4 range", s)
	}
	return p, nil
}

// ttl is how long a Reader keeps its answer: every Site and every new node asks.
const ttl = 10 * time.Second

// Reader reads the settings, again after a few seconds.
type Reader struct {
	Client client.Reader // the apiserver, not a cache
	Clock  clock.PassiveClock

	mu    sync.Mutex
	last  Settings
	until time.Time
}

// Get returns the settings; without the ConfigMap, those that make no pools.
func (r *Reader) Get(ctx context.Context) (Settings, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Clock.Now().Before(r.until) {
		return r.last, nil
	}
	s, err := r.read(ctx)
	if err != nil {
		return Settings{}, err
	}
	r.last, r.until = s, r.Clock.Now().Add(ttl)
	return s, nil
}

func (r *Reader) read(ctx context.Context) (Settings, error) {
	var cm corev1.ConfigMap
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: edgev1.Namespace, Name: edgev1.SiteSettingsName}, &cm)
	switch {
	case apierrors.IsNotFound(err):
		return Settings{}, nil
	case apierrors.IsForbidden(err): // an older manifest: nobody can tell whether there are pools
		return invalid(err), nil
	case err != nil:
		return Settings{}, err
	}
	s, err := Parse(cm.Data)
	if err != nil {
		return invalid(err), nil
	}
	return s, nil
}

func invalid(err error) Settings {
	return Settings{Pools: true, Invalid: fmt.Sprintf("ConfigMap %s/%s: %v", edgev1.Namespace, edgev1.SiteSettingsName, err)}
}
