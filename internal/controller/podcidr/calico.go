package podcidr

import (
	"context"
	"net/netip"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Reserved returns the ranges no Site may overlap.
type Reserved func(ctx context.Context) ([]netip.Prefix, error)

// NoneReserved reserves nothing.
func NoneReserved(context.Context) ([]netip.Prefix, error) { return nil, nil }

var ipPools = schema.GroupVersionKind{Group: "crd.projectcalico.org", Version: "v1", Kind: "IPPoolList"}

// CalicoPools reserves the enabled IPv4 pools of Calico IPAM, which KubeEdge nodes use.
// Disabled pools are skipped: they may exist only to route a Site's range.
func CalicoPools(r client.Reader) Reserved {
	return func(ctx context.Context) ([]netip.Prefix, error) {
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
			if pfx, err := netip.ParsePrefix(cidr); err == nil && pfx.Addr().Is4() {
				out = append(out, pfx.Masked())
			}
		}
		return out, nil
	}
}
