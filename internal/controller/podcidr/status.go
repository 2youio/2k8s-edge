package podcidr

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

// NoRange takes from a Site's status what an earlier one had about its range.
func NoRange(st *edgev1.SiteStatus) {
	meta.RemoveStatusCondition(&st.Conditions, edgev1.SiteRangeFull)
	meta.RemoveStatusCondition(&st.Conditions, edgev1.SiteRangeConflict)
}

// SiteStatus fills the part of a Site's status about its range; mine are the Site's nodes.
func SiteStatus(ctx context.Context, c client.Reader, reservedRanges Reserved, s *edgev1.Site, mine []corev1.Node, st *edgev1.SiteStatus) error {
	rng, ok := SiteRange(s)
	if !ok {
		NoRange(st)
		return nil
	}
	var all corev1.NodeList
	if err := c.List(ctx, &all, client.UnsafeDisableDeepCopy); err != nil {
		return err
	}
	var sites edgev1.SiteList
	if err := c.List(ctx, &sites, client.UnsafeDisableDeepCopy); err != nil {
		return err
	}
	reserved, err := reservedRanges(ctx)
	if err != nil {
		return err
	}
	for i := range mine {
		n := &mine[i]
		if c, ok := NodeCIDR(n); ok && rng.Overlaps(c) {
			st.PodCIDRAllocations = append(st.PodCIDRAllocations, edgev1.PodCIDRAllocation{Node: n.Name, PodCIDR: c.String()})
		}
	}
	slices.SortFunc(st.PodCIDRAllocations, func(a, b edgev1.PodCIDRAllocation) int { return strings.Compare(a.Node, b.Node) })
	free := Free(rng, s.Spec.MaskSize(), Used(all.Items))
	st.PodCIDRsFree = &free

	set := func(condition string, on bool, trueReason, falseReason, msg string) {
		c := metav1.Condition{Type: condition, Status: metav1.ConditionFalse, Reason: falseReason, Message: msg,
			ObservedGeneration: s.Generation}
		if on {
			c.Status, c.Reason = metav1.ConditionTrue, trueReason
		}
		meta.SetStatusCondition(&st.Conditions, c)
	}
	conflict := Conflict(s, sites.Items, reserved)
	set(edgev1.SiteRangeConflict, conflict != "", "Overlap", "NoOverlap", conflict)
	set(edgev1.SiteRangeFull, free == 0, "NoFreeBlock", "BlocksFree", fmt.Sprintf("%d free /%d in %s", free, s.Spec.MaskSize(), rng))
	return nil
}
