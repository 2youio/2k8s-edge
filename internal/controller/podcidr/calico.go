package podcidr

import (
	"context"
	"net/netip"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Reserved returns the ranges no Site may overlap.
type Reserved func(ctx context.Context) ([]netip.Prefix, error)

// poolsTTL is how long CalicoPools keeps its answer: pools almost never change, and
// every Site's status asks.
const poolsTTL = time.Minute

var ipPools = schema.GroupVersionKind{Group: "crd.projectcalico.org", Version: "v1", Kind: "IPPoolList"}

// CalicoPools reserves the enabled IPv4 pools of Calico IPAM, which KubeEdge nodes use.
// Disabled pools are skipped: they may exist only to route a Site's range.
func CalicoPools(r client.Reader, clk clock.PassiveClock) Reserved {
	var mu sync.Mutex
	var last []netip.Prefix
	var until time.Time
	return func(ctx context.Context) ([]netip.Prefix, error) {
		mu.Lock()
		defer mu.Unlock()
		if clk.Now().Before(until) {
			return last, nil
		}
		pools, err := listPools(ctx, r)
		if err != nil {
			return nil, err
		}
		last, until = pools, clk.Now().Add(poolsTTL)
		return last, nil
	}
}

func listPools(ctx context.Context, r client.Reader) ([]netip.Prefix, error) {
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(ipPools)
	if err := r.List(ctx, &list); err != nil {
		if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []netip.Prefix
	for _, p := range list.Items {
		if off, _, _ := unstructured.NestedBool(p.Object, "spec", "disabled"); off {
			continue
		}
		cidr, _, _ := unstructured.NestedString(p.Object, "spec", "cidr")
		if pfx, ok := parseIPv4(cidr); ok {
			out = append(out, pfx)
		}
	}
	return out, nil
}
