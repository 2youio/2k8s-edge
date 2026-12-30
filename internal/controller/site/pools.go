package site

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/controller/podcidr"
	"github.com/2youio/2k8s-edge/internal/controller/sitesettings"
)

const (
	// poolsTTL is how long the list of pools serves the Sites that have theirs.
	poolsTTL = 10 * time.Second
	// disabledPause is how long a disabled pool is kept for a node that has just joined.
	disabledPause = 10 * time.Second
	// goneNodesGrace is how long Calico has to free the addresses of nodes that are gone.
	goneNodesGrace = 15 * time.Minute
)

var calico = schema.GroupVersion{Group: "crd.projectcalico.org", Version: "v1"}

// Pools keeps the Calico IPPool of each Site. Only one Site at a time may be seen to: two could get
// the same range.
type Pools struct {
	Client client.Client
	// Live reads from the apiserver: a cache may not show the range that was given last.
	Live  client.Reader
	Clock clock.PassiveClock
	// DefaultRange is that of --default-pod-cidr.
	DefaultRange netip.Prefix

	last  []unstructured.Unstructured
	until time.Time
}

// problem is why a Site is not Ready; the zero one is none.
type problem struct{ reason, message string }

func problemf(reason, format string, args ...any) problem {
	return problem{reason, fmt.Sprintf(format, args...)}
}

// errNoCalico is that of a cluster without Calico's CRDs.
var errNoCalico = errors.New("the cluster has no Calico with IPPools")

// refused makes a problem of an error that another try does not mend.
func refused(err error) (problem, error) {
	switch {
	case errors.Is(err, errNoCalico):
		return problem{edgev1.ReasonNotAllowed, err.Error()}, nil
	case apierrors.IsForbidden(err), apierrors.IsInvalid(err):
		return problemf(edgev1.ReasonNotAllowed, "2k8s-hub needs the rights of 2k8s-edge-calico.yaml: %v", err), nil
	}
	return problem{}, err
}

// ensure sees to it that the Site has its pool, and fills st with what the pool has. When there is
// something to do, it reads s again.
func (p *Pools) ensure(ctx context.Context, s *edgev1.Site, set sitesettings.Settings, st *edgev1.SiteStatus) (problem, error) {
	if p.Clock.Now().Before(p.until) {
		if own := poolOf(p.last, s); own != nil && s.Status.PodCIDR != "" && s.Status.IPPool == own.GetName() && settled(own, s, set) {
			return problem{}, nil
		}
	}
	if err := p.Live.Get(ctx, client.ObjectKeyFromObject(s), s); err != nil {
		return refused(err)
	}
	st.PodCIDR, st.NodeCIDRMaskSize, st.IPPool = s.Status.PodCIDR, s.Status.NodeCIDRMaskSize, s.Status.IPPool
	pools, err := p.list(ctx, "IPPool")
	if err != nil {
		return refused(err)
	}
	p.last, p.until = pools, p.Clock.Now().Add(poolsTTL)
	why, wrote, err := p.fix(ctx, s, set, st)
	if wrote || err != nil {
		p.until = time.Time{}
	}
	if err != nil {
		return refused(err)
	}
	return why, nil
}

// settled reports whether nothing is to be done about a pool.
func settled(own *unstructured.Unstructured, s *edgev1.Site, set sitesettings.Settings) bool {
	rng, mask := rangeOf(own)
	return rng.String() == s.Status.PodCIDR && s.Status.NodeCIDRMaskSize != nil && *s.Status.NodeCIDRMaskSize == mask &&
		(set.Invalid != "" || len(differences(own, wanted(s.Name, rng, mask, set.IPPool))) == 0)
}

// fix makes the pool of a Site, takes one over, or puts its fields back; wrote says that a pool is another now.
func (p *Pools) fix(ctx context.Context, s *edgev1.Site, set sitesettings.Settings, st *edgev1.SiteStatus) (why problem, wrote bool, err error) {
	if own := poolOf(p.last, s); own != nil {
		return p.keep(ctx, s, set, st, own)
	}
	if set.Invalid != "" {
		return problem{edgev1.ReasonInvalidSettings, set.Invalid}, false, nil
	}
	mask := set.NodeCIDRMaskSize
	for _, v := range []*int32{st.NodeCIDRMaskSize, s.Spec.NodeCIDRMaskSize} {
		if v != nil {
			mask = *v
			break
		}
	}
	if mask < sitesettings.MinBlockSize || mask > sitesettings.MaxBlockSize {
		return problemf(edgev1.ReasonInvalidBlockSize, "nodeCIDRMaskSize is %d, and Calico needs %d to %d", mask, sitesettings.MinBlockSize, sitesettings.MaxBlockSize), false, nil
	}
	rng, given := podcidr.ParseIPv4(cmp.Or(st.PodCIDR, s.Spec.PodCIDR))
	if !given {
		if rng, why, err = p.choose(ctx, s, set, mask); err != nil || why.reason != "" {
			return why, false, err
		}
		// First the record: if this hub ends now, the next one goes on with this range.
		st.PodCIDR, st.NodeCIDRMaskSize = rng.String(), &mask
		if err := writeStatus(ctx, p.Client, s, st); err != nil {
			return problem{}, false, err
		}
		return p.create(ctx, s, set, st, rng, mask)
	}
	if rng.Bits() > int(mask) {
		return problemf(edgev1.ReasonInvalidBlockSize, "a block of /%d does not fit into the range %s", mask, rng), false, nil
	}
	recorded := st.PodCIDR != "" // then it was in order once, and stays
	if !recorded && set.PodCIDR.IsValid() && (set.PodCIDR.Bits() > rng.Bits() || !set.PodCIDR.Overlaps(rng)) {
		return problemf(edgev1.ReasonOutsideRange, "%s is not in %s, the range of all sites", rng, set.PodCIDR), false, nil
	}
	want := wanted(s.Name, rng, mask, set.IPPool)
	found := slices.IndexFunc(p.last, func(o unstructured.Unstructured) bool {
		r, _ := rangeOf(&o)
		return r == rng && o.GetLabels()[edgev1.LabelPoolSite] == ""
	})
	except := ""
	if found >= 0 {
		except = p.last[found].GetName()
		if d := differences(&p.last[found], want); len(d) > 0 {
			return problemf(edgev1.ReasonPoolDiffers, "IPPool %s has the range %s, but another %s than the site", except, rng, strings.Join(d, ", ")), false, nil
		}
	}
	claims, err := p.claims(ctx, s, set, except, func(o *edgev1.Site) bool { return nodes.Older(o, s) })
	if err != nil {
		return problem{}, false, err
	}
	if recorded {
		claims = slices.DeleteFunc(claims, func(c claim) bool { return c.of == reservedCIDRs })
	}
	if others := overlapping(rng, claims); others != "" {
		return problemf(edgev1.ReasonOverlap, "%s overlaps %s", rng, others), false, nil
	}
	if found < 0 {
		return p.create(ctx, s, set, st, rng, mask)
	}
	from := &p.last[found]
	to := from.DeepCopy()
	labels := to.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[edgev1.LabelPoolSite] = s.Name
	to.SetLabels(labels)
	if err := nodes.Patch(ctx, p.Client, to, from); err != nil {
		return problem{}, false, err
	}
	record(st, to)
	return problem{}, true, nil
}

// create makes the pool of a Site.
func (p *Pools) create(ctx context.Context, s *edgev1.Site, set sitesettings.Settings, st *edgev1.SiteStatus, rng netip.Prefix, mask int32) (problem, bool, error) {
	if i := slices.IndexFunc(p.last, func(o unstructured.Unstructured) bool { return o.GetName() == s.Name }); i >= 0 {
		r, _ := rangeOf(&p.last[i])
		return problemf(edgev1.ReasonPoolDiffers, "there is an IPPool %s with the range %s, and the site needs one of this name with %s", s.Name, r, rng), false, nil
	}
	u := &unstructured.Unstructured{Object: map[string]any{"spec": wanted(s.Name, rng, mask, set.IPPool)}}
	u.SetGroupVersionKind(calico.WithKind("IPPool"))
	u.SetName(s.Name)
	u.SetLabels(map[string]string{edgev1.LabelPoolSite: s.Name})
	if err := p.Client.Create(ctx, u); err != nil {
		return problem{}, false, err
	}
	record(st, u)
	return problem{}, true, nil
}

// keep puts back what was changed in the pool of a Site. Its range and its block size cannot be
// changed in place: where they are others than those of the Site, somebody has made the pool again.
func (p *Pools) keep(ctx context.Context, s *edgev1.Site, set sitesettings.Settings, st *edgev1.SiteStatus, own *unstructured.Unstructured) (problem, bool, error) {
	rng, mask := rangeOf(own)
	if want, ok := podcidr.ParseIPv4(cmp.Or(st.PodCIDR, s.Spec.PodCIDR)); ok && want != rng {
		return problemf(edgev1.ReasonPoolDiffers, "IPPool %s has the range %s, and the site %s", own.GetName(), rng, want), false, nil
	}
	if want := cmp.Or(st.NodeCIDRMaskSize, s.Spec.NodeCIDRMaskSize); want != nil && *want != mask {
		return problemf(edgev1.ReasonPoolDiffers, "IPPool %s has the blockSize %d, and the site %d", own.GetName(), mask, *want), false, nil
	}
	record(st, own)
	if set.Invalid != "" {
		return problem{}, false, nil
	}
	want := wanted(s.Name, rng, mask, set.IPPool)
	changed := differences(own, want)
	if len(changed) == 0 {
		return problem{}, false, nil
	}
	to := own.DeepCopy()
	for _, field := range changed {
		if field == "disabled" {
			unstructured.RemoveNestedField(to.Object, "spec", field)
		} else if err := unstructured.SetNestedField(to.Object, want[field], "spec", field); err != nil {
			return problem{}, false, err
		}
	}
	nodes.SetAnnotation(to, edgev1.AnnotationPoolDisabled, "")
	return problem{}, true, nodes.Patch(ctx, p.Client, to, own)
}

// record writes down which pool a Site has.
func record(st *edgev1.SiteStatus, pool *unstructured.Unstructured) {
	rng, mask := rangeOf(pool)
	st.PodCIDR, st.NodeCIDRMaskSize, st.IPPool = rng.String(), &mask, pool.GetName()
}

// choose returns the lowest free range for a Site that names none.
func (p *Pools) choose(ctx context.Context, s *edgev1.Site, set sitesettings.Settings, mask int32) (netip.Prefix, problem, error) {
	if !set.PodCIDR.IsValid() {
		return netip.Prefix{}, problemf(edgev1.ReasonNoRange, "set podCIDR in the Site, or in the ConfigMap %s/%s the range to choose from", edgev1.Namespace, edgev1.SiteSettingsName), nil
	}
	size := set.PodCIDRMaskSize
	if v := s.Spec.PodCIDRMaskSize; v != nil {
		size = *v
	}
	if size > mask {
		return netip.Prefix{}, problemf(edgev1.ReasonInvalidBlockSize, "a block of /%d does not fit into a range of /%d", mask, size), nil
	}
	claims, err := p.claims(ctx, s, set, "", func(*edgev1.Site) bool { return true })
	if err != nil {
		return netip.Prefix{}, problem{}, err
	}
	used := make([]netip.Prefix, len(claims))
	for i, c := range claims {
		used[i] = c.Prefix
	}
	// Blocks that a deleted pool has left may still be in use somewhere: such a range is the last to take.
	blocks, err := p.list(ctx, "IPAMBlock")
	if err != nil {
		return netip.Prefix{}, problem{}, err
	}
	left := slices.Clone(used)
	for i := range blocks {
		if r, _ := rangeOf(&blocks[i]); r.IsValid() {
			left = append(left, r)
		}
	}
	for _, u := range [][]netip.Prefix{left, used} {
		if rng, ok := podcidr.Next(set.PodCIDR, int(size), u); ok {
			return rng, problem{}, nil
		}
	}
	return netip.Prefix{}, problemf(edgev1.ReasonNoFreeRange, "no /%d is free in %s, the range of all sites", size, set.PodCIDR), nil
}

// claim is a range that a new pool may not have, and whose it is.
type claim struct {
	netip.Prefix
	of string
}

const reservedCIDRs = "reservedCIDRs"

// claims returns what a pool for s may not overlap: all pools but one, the ranges that other Sites have or,
// if before says so, want, and the addresses of the nodes.
func (p *Pools) claims(ctx context.Context, s *edgev1.Site, set sitesettings.Settings, except string, before func(*edgev1.Site) bool) ([]claim, error) {
	var out []claim
	add := func(cidr, of string) {
		if r, ok := podcidr.ParseIPv4(cidr); ok {
			out = append(out, claim{r, of})
		}
	}
	for i := range p.last {
		if o := &p.last[i]; o.GetName() != except {
			r, _ := rangeOf(o)
			add(r.String(), "IPPool "+o.GetName())
		}
	}
	var sites edgev1.SiteList
	if err := p.Live.List(ctx, &sites); err != nil {
		return nil, err
	}
	for i := range sites.Items {
		o := &sites.Items[i]
		if o.Name == s.Name {
			continue
		}
		add(o.Status.PodCIDR, "Site "+o.Name)
		if o.Status.PodCIDR == "" && before(o) {
			add(o.Spec.PodCIDR, "Site "+o.Name)
		}
	}
	var list corev1.NodeList
	if err := p.Live.List(ctx, &list); err != nil {
		return nil, err
	}
	for i := range list.Items {
		n := &list.Items[i]
		if r, ok := podcidr.NodeCIDR(n); ok {
			add(r.String(), "the podCIDR of node "+n.Name)
		}
		add(nodes.InternalIP(n)+"/32", "the address of node "+n.Name)
	}
	if p.DefaultRange.IsValid() {
		out = append(out, claim{p.DefaultRange, "--default-pod-cidr"})
	}
	for _, r := range set.Reserved {
		out = append(out, claim{r, reservedCIDRs})
	}
	return out, nil
}

// overlapping names the claims that overlap a range, "" for none.
func overlapping(rng netip.Prefix, claims []claim) string {
	var out []string
	for _, c := range claims {
		if c.Overlaps(rng) {
			out = append(out, fmt.Sprintf("%s of %s", c.Prefix, c.of))
		}
	}
	return nodes.Names(out)
}

// release sees to it that the pool of a deleted Site goes, once no node needs it. done says that the
// Site can go too, again when to look next, if not after the usual time.
func (p *Pools) release(ctx context.Context, s *edgev1.Site) (why problem, again time.Duration, done bool, err error) {
	p.until = time.Time{}
	var in corev1.NodeList
	if err := p.Live.List(ctx, &in, client.MatchingLabels{edgev1.LabelSite: s.Name}); err != nil {
		return problem{}, 0, false, err
	}
	pools, err := p.list(ctx, "IPPool")
	if err != nil && !errors.Is(err, errNoCalico) && (s.Status.IPPool != "" || !apierrors.IsForbidden(err)) {
		return deleting(err)
	}
	own := poolOf(pools, s)
	if len(in.Items) > 0 {
		names := make([]string, len(in.Items))
		for i := range in.Items {
			names[i] = in.Items[i].Name
		}
		if own != nil && own.GetAnnotations()[edgev1.AnnotationPoolDisabled] != "" {
			if err := p.disable(ctx, own, false); err != nil {
				return deleting(err)
			}
		}
		return problemf(edgev1.ReasonDeleting, "the site is being deleted, and still has nodes: %s", nodes.Names(names)), 0, false, nil
	}
	if own == nil {
		return problem{}, 0, true, nil
	}
	since, err := time.Parse(time.RFC3339, own.GetAnnotations()[edgev1.AnnotationPoolDisabled])
	if off, _, _ := unstructured.NestedBool(own.Object, "spec", "disabled"); err != nil || !off {
		if err := p.disable(ctx, own, true); err != nil {
			return deleting(err)
		}
		since = p.Clock.Now()
	}
	wait := problemf(edgev1.ReasonDeleting, "the site is being deleted, and its IPPool %s goes when no address of it is in use", own.GetName())
	if left := disabledPause - p.Clock.Since(since); left > 0 {
		return wait, left, false, nil
	}
	used, err := p.inUse(ctx, own, s)
	if err != nil {
		return deleting(err)
	}
	if used != "" {
		wait.message += ": " + used
		return wait, 0, false, nil
	}
	rv, uid := own.GetResourceVersion(), own.GetUID()
	if err := p.Client.Delete(ctx, own, client.Preconditions{UID: &uid, ResourceVersion: &rv}); client.IgnoreNotFound(err) != nil {
		return deleting(err)
	}
	return problem{}, 0, true, nil
}

// deleting is what release returns for an error.
func deleting(err error) (problem, time.Duration, bool, error) {
	why, err := refused(err)
	why.reason = edgev1.ReasonDeleting
	return why, 0, false, err
}

// disable turns a pool off, with the time of it, or on again. Pods keep their addresses either way.
func (p *Pools) disable(ctx context.Context, pool *unstructured.Unstructured, off bool) error {
	to := pool.DeepCopy()
	at := ""
	if off {
		at = p.Clock.Now().UTC().Format(time.RFC3339)
	}
	nodes.SetAnnotation(to, edgev1.AnnotationPoolDisabled, at)
	if err := unstructured.SetNestedField(to.Object, off, "spec", "disabled"); err != nil {
		return err
	}
	return nodes.Patch(ctx, p.Client, to, pool)
}

// inUse names the nodes with addresses of a pool. Those of nodes that are gone, Calico frees; if it does
// not, they count only for a time.
func (p *Pools) inUse(ctx context.Context, pool *unstructured.Unstructured, s *edgev1.Site) (string, error) {
	blocks, err := p.list(ctx, "IPAMBlock")
	if err != nil {
		return "", err
	}
	rng, _ := rangeOf(pool)
	var holders []string
	for i := range blocks {
		if r, _ := rangeOf(&blocks[i]); r.IsValid() && r.Overlaps(rng) {
			holders = append(holders, holdersOf(&blocks[i])...)
		}
	}
	if len(holders) == 0 {
		return "", nil
	}
	slices.Sort(holders)
	holders = slices.Compact(holders)
	if p.Clock.Since(s.DeletionTimestamp.Time) >= goneNodesGrace {
		var all corev1.NodeList
		if err := p.Live.List(ctx, &all); err != nil {
			return "", err
		}
		holders = slices.DeleteFunc(holders, func(name string) bool {
			return !slices.ContainsFunc(all.Items, func(n corev1.Node) bool { return n.Name == name })
		})
	}
	return nodes.Names(holders), nil
}

// holdersOf returns the nodes with addresses of an IPAMBlock, "unknown" for one that Calico does not name.
// A block without addresses in use has none, whosever it is.
func holdersOf(block *unstructured.Unstructured) []string {
	spec, _, _ := unstructured.NestedMap(block.Object, "spec")
	if deleted, _ := spec["deleted"].(bool); deleted {
		return nil
	}
	allocations, _ := spec["allocations"].([]any)
	attributes, _ := spec["attributes"].([]any)
	affinity, _ := spec["affinity"].(string)
	owner := cmp.Or(strings.TrimPrefix(affinity, "host:"), "unknown")
	var out []string
	for _, a := range allocations {
		i, ok := a.(int64)
		if !ok {
			continue // null: free
		}
		name := owner
		if i >= 0 && i < int64(len(attributes)) {
			if m, ok := attributes[i].(map[string]any); ok {
				if node, _, _ := unstructured.NestedString(m, "secondary", "node"); node != "" {
					name = node
				}
			}
		}
		out = append(out, name)
	}
	return out
}

func (p *Pools) list(ctx context.Context, kind string) ([]unstructured.Unstructured, error) {
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(calico.WithKind(kind + "List"))
	err := p.Live.List(ctx, &list)
	if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		err = errNoCalico
	}
	return list.Items, err
}

// poolOf returns the pool with the label of a Site; of several, the one that its status names.
func poolOf(pools []unstructured.Unstructured, s *edgev1.Site) *unstructured.Unstructured {
	var out *unstructured.Unstructured
	for i := range pools {
		if o := &pools[i]; o.GetLabels()[edgev1.LabelPoolSite] == s.Name && (out == nil || o.GetName() == s.Status.IPPool) {
			out = o
		}
	}
	return out
}

// rangeOf returns the IPv4 range and the block size of an IPPool, or the range of an IPAMBlock.
func rangeOf(o *unstructured.Unstructured) (netip.Prefix, int32) {
	cidr, _, _ := unstructured.NestedString(o.Object, "spec", "cidr")
	size, ok, _ := unstructured.NestedInt64(o.Object, "spec", "blockSize")
	if !ok {
		size = poolDefaults["blockSize"].(int64)
	}
	rng, _ := podcidr.ParseIPv4(cidr)
	return rng, int32(size)
}

// poolDefaults are the values that Calico has for fields that are not there.
var poolDefaults = map[string]any{"blockSize": int64(26), "ipipMode": "Never", "vxlanMode": "Never", "natOutgoing": false,
	"disableBGPExport": false, "disabled": false, "allowedUses": []any{"Workload", "Tunnel"}, "nodeSelector": "all()"}

// wanted is the spec of a Site's pool. Calico's own defaults do not come with its CRDs, so the modes and
// the uses are always there.
func wanted(site string, rng netip.Prefix, mask int32, more sitesettings.IPPool) map[string]any {
	spec := map[string]any{"cidr": rng.String(), "blockSize": int64(mask), "nodeSelector": fmt.Sprintf("%s == '%s'", edgev1.LabelSite, site),
		"ipipMode": cmp.Or(more.IPIPMode, "Never"), "vxlanMode": cmp.Or(more.VXLANMode, "Never"), "allowedUses": []any{"Workload", "Tunnel"}}
	for field, v := range map[string]*bool{"natOutgoing": more.NATOutgoing, "disableBGPExport": more.DisableBGPExport} {
		if v != nil {
			spec[field] = *v
		}
	}
	return spec
}

// differences names the fields of a pool that are not as wanted, and "disabled" if it is. Fields that
// nobody wants do not count.
func differences(pool *unstructured.Unstructured, want map[string]any) []string {
	have, _, _ := unstructured.NestedMap(pool.Object, "spec")
	var out []string
	for field, w := range want {
		if !same(field, have[field], w) {
			out = append(out, field)
		}
	}
	if !same("disabled", have["disabled"], false) {
		out = append(out, "disabled")
	}
	slices.Sort(out)
	return out
}

func same(field string, have, want any) bool {
	if list, ok := have.([]any); have == nil || have == "" || ok && len(list) == 0 {
		have = poolDefaults[field]
	}
	switch w := want.(type) {
	case []any:
		h, _ := have.([]any)
		return len(h) == len(w) && !slices.ContainsFunc(w, func(v any) bool { return !slices.Contains(h, v) })
	case string:
		h, _ := have.(string)
		if field == "cidr" {
			r, _ := podcidr.ParseIPv4(h)
			return r.String() == w
		}
		if field == "nodeSelector" {
			plain := strings.NewReplacer(" ", "", `"`, "'")
			return plain.Replace(h) == plain.Replace(w)
		}
		return h == w
	}
	return have == want
}

// writeStatus replaces the status of a Site, if it is another. A merge patch would leave out counts that are
// 0, and the CRD requires them.
func writeStatus(ctx context.Context, c client.Client, s *edgev1.Site, st *edgev1.SiteStatus) error {
	patch, err := json.Marshal([]any{map[string]any{"op": "add", "path": "/status", "value": st}})
	if err != nil {
		return err
	}
	if err := c.Status().Patch(ctx, s, client.RawPatch(types.JSONPatchType, patch)); err != nil {
		return fmt.Errorf("write the status: %w", err)
	}
	return nil
}
