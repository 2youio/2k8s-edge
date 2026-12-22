// Package nodegroup keeps the sites of the edge nodes and KubeEdge's NodeGroups in step while a
// cluster has nodes of both: cloudcore filters endpoints by NodeGroup, 2k8s-kube-api by zone.
package nodegroup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// Resource is KubeEdge's NodeGroup: a cluster that serves it has KubeEdge.
var Resource = schema.GroupVersionResource{Group: "apps.kubeedge.io", Version: "v1alpha1", Resource: "nodegroups"}

var kind = Resource.GroupVersion().WithKind("NodeGroup")

// labelBelongingTo is KubeEdge's label of the NodeGroup that it counts a node in.
const labelBelongingTo = "apps.kubeedge.io/belonging-to"

// batch is how long changes are gathered for a pass: one conversion makes several.
const batch = time.Second

// Settled reports whether a node's site and zone are those of its NodeGroup. They are what
// 2k8s-kube-api goes by, so a node must not be converted before.
func Settled(n *corev1.Node) bool {
	site, group := n.Labels[edgev1.LabelSite], n.Labels[labelBelongingTo]
	return (group == "" || group == site) && (site == "" || n.Labels[corev1.LabelTopologyZone] == site)
}

// Reconciler puts each edge node of a site into the NodeGroup of the same name, and gives each
// member of a NodeGroup the site and the zone of that name. What changed since they were last
// the same, by AnnotationNodeGroup, wins; between two that never were, the site does.
type Reconciler struct {
	Client client.Client
	// Groups reads NodeGroups; the manager's cache does.
	Groups   client.Reader
	Recorder events.EventRecorder
}

// group is a NodeGroup with the changes of a pass.
type group struct {
	from, to *unstructured.Unstructured
	nodes    sets.Set[string]
	match    labels.Selector // nil without matchLabels
}

// selects reports whether the group has the node by its matchLabels: then only a person can
// take it out.
func (g *group) selects(n *corev1.Node) bool {
	return g.match != nil && g.match.Matches(labels.Set(n.Labels))
}

// groups are all NodeGroups by name.
type groups struct {
	byName map[string]*group
	// of has the groups that list a node; selecting are those with matchLabels.
	of        map[string]sets.Set[string]
	selecting []string
}

// with returns the names of the groups a node is in, sorted.
func (gs *groups) with(n *corev1.Node) []string {
	in := gs.of[n.Name].UnsortedList()
	for _, name := range gs.selecting {
		if gs.byName[name].selects(n) && !slices.Contains(in, name) {
			in = append(in, name)
		}
	}
	slices.Sort(in)
	return in
}

// Reconcile implements reconcile.Reconciler. Each pass is over all nodes and groups.
func (r *Reconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	var list corev1.NodeList // only read
	if err := r.Client.List(ctx, &list, client.UnsafeDisableDeepCopy); err != nil {
		return ctrl.Result{}, err
	}
	// Without a KubeEdge node nobody reads NodeGroups, and they may be on their way out.
	if !slices.ContainsFunc(list.Items, func(n corev1.Node) bool { return nodes.IsKubeEdge(&n) }) {
		return ctrl.Result{}, nil
	}
	gs, err := r.read(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	changed := map[*corev1.Node]*corev1.Node{}
	for i := range list.Items {
		if n := &list.Items[i]; nodes.IsAnyEdge(n) {
			if to := r.sync(ctx, gs, n); to != nil {
				changed[n] = to
			}
		}
	}
	var errs []error
	failed := sets.New[string]()
	for _, name := range slices.Sorted(maps.Keys(gs.byName)) {
		if err := r.write(ctx, gs.byName[name]); err != nil {
			errs = append(errs, fmt.Errorf("NodeGroup %s: %w", name, err))
			failed.Insert(name)
		}
	}
	for from, to := range changed {
		if failed.Has(to.Annotations[edgev1.AnnotationNodeGroup]) || failed.Has(from.Annotations[edgev1.AnnotationNodeGroup]) {
			continue // the annotation would say that they are in step
		}
		if err := nodes.Patch(ctx, r.Client, to, from); err != nil {
			errs = append(errs, fmt.Errorf("node %s: %w", from.Name, err))
		}
	}
	return ctrl.Result{}, errors.Join(errs...)
}

func (r *Reconciler) read(ctx context.Context) (*groups, error) {
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(kind)
	if err := r.Groups.List(ctx, &list); err != nil {
		return nil, err
	}
	out := &groups{byName: map[string]*group{}, of: map[string]sets.Set[string]{}}
	for i := range list.Items {
		u := &list.Items[i]
		if u.GetDeletionTimestamp() != nil {
			continue
		}
		g := &group{from: u, to: u.DeepCopy()}
		names, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "nodes")
		g.nodes = sets.New(names...)
		for n := range g.nodes {
			if out.of[n] == nil {
				out.of[n] = sets.New[string]()
			}
			out.of[n].Insert(u.GetName())
		}
		if match, _, _ := unstructured.NestedStringMap(u.Object, "spec", "matchLabels"); len(match) > 0 {
			g.match = labels.SelectorFromSet(match)
			out.selecting = append(out.selecting, u.GetName())
		}
		out.byName[u.GetName()] = g
	}
	return out, nil
}

// current returns the group a node is in: of several, the one that KubeEdge has settled on.
func current(gs *groups, n *corev1.Node) string {
	in := gs.with(n)
	for _, name := range []string{n.Labels[labelBelongingTo], n.Annotations[edgev1.AnnotationNodeGroup], n.Labels[edgev1.LabelSite]} {
		if slices.Contains(in, name) {
			return name
		}
	}
	if len(in) == 0 {
		return ""
	}
	return in[0]
}

// sync brings a node's site and NodeGroup together. It changes the groups, and returns the node
// as it must become, or nil if it is that already.
func (r *Reconciler) sync(ctx context.Context, gs *groups, n *corev1.Node) *corev1.Node {
	was, in, site := n.Annotations[edgev1.AnnotationNodeGroup], current(gs, n), n.Labels[edgev1.LabelSite]
	switch {
	case in == site:
	case was == "" && site == "", was != "" && was == site && in != "":
		site = in
	case was != "" && was == site && gs.byName[was] != nil: // taken out of its group
		site = ""
	default: // also when the group is gone: its nodes stay in their site
		if why := move(gs, n, site); why != "" {
			log.FromContext(ctx).Info("node not in the NodeGroup of its site", "node", n.Name, "site", site, "why", why)
			r.Recorder.Eventf(n, nil, corev1.EventTypeWarning, "NotInNodeGroup", "SyncNodeGroup", "site %s: %s", site, why)
			return nil
		}
	}
	zone := n.Labels[corev1.LabelTopologyZone]
	if site != "" {
		zone = site
		// Else KubeEdge takes the zone off the nodes of the group.
		_ = unstructured.SetNestedField(gs.byName[site].to.Object, true, "spec", "topologyEnabled")
	} else if zone == was || zone == n.Labels[edgev1.LabelSite] {
		zone = ""
	}
	if was == site && n.Labels[edgev1.LabelSite] == site && n.Labels[corev1.LabelTopologyZone] == zone {
		return nil
	}
	to := n.DeepCopy()
	nodes.SetLabel(to, edgev1.LabelSite, site)
	nodes.SetLabel(to, corev1.LabelTopologyZone, zone)
	nodes.SetAnnotation(to, edgev1.AnnotationNodeGroup, site)
	return to
}

// move takes a node out of all groups but that of its site, "" for none, and puts it into that
// one. It returns why it cannot.
func move(gs *groups, n *corev1.Node, site string) string {
	in := gs.with(n)
	for _, name := range in {
		if name != site && gs.byName[name].selects(n) {
			return fmt.Sprintf("NodeGroup %s selects the node by its labels", name)
		}
	}
	if site != "" && gs.byName[site] == nil {
		if errs := validation.IsDNS1123Subdomain(site); len(errs) > 0 {
			return "no NodeGroup can have this name: " + strings.Join(errs, "; ")
		}
		u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{}}}
		u.SetGroupVersionKind(kind)
		u.SetName(site)
		gs.byName[site] = &group{to: u, nodes: sets.New[string]()}
	}
	for _, name := range in {
		if name != site {
			gs.byName[name].nodes.Delete(n.Name)
		}
	}
	if site != "" && !slices.Contains(in, site) {
		gs.byName[site].nodes.Insert(n.Name)
	}
	return ""
}

func (r *Reconciler) write(ctx context.Context, g *group) error {
	names := []string{}
	if g.from != nil {
		names, _, _ = unstructured.NestedStringSlice(g.from.Object, "spec", "nodes")
	}
	if !g.nodes.Equal(sets.New(names...)) {
		_ = unstructured.SetNestedStringSlice(g.to.Object, sets.List(g.nodes), "spec", "nodes") // spec is an object
	}
	if g.from == nil {
		err := r.Client.Create(ctx, g.to)
		if apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("it is new, or being deleted: %w", err)
		}
		return err
	}
	if equality.Semantic.DeepEqual(g.from.Object["spec"], g.to.Object["spec"]) {
		return nil
	}
	return nodes.Patch(ctx, r.Client, g.to, g.from)
}

// SetupWithManager registers the controller.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(kind)
	pass := func(q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		q.AddAfter(reconcile.Request{NamespacedName: client.ObjectKey{Name: "all"}}, batch)
	}
	all := handler.Funcs{
		CreateFunc: func(_ context.Context, _ event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			pass(q)
		},
		UpdateFunc: func(_ context.Context, _ event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			pass(q)
		},
		DeleteFunc: func(_ context.Context, _ event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			pass(q)
		},
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("edge-nodegroup").
		// Not after milliseconds: a pass needs the nodes and the groups of the same time.
		WithOptions(controller.Options{RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](batch, time.Minute)}).
		Watches(u, all, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.Node{}, all, builder.WithPredicates(predicate.Funcs{
			UpdateFunc: relevant,
			DeleteFunc: func(event.DeleteEvent) bool { return false },
		})).
		Complete(r)
}

// relevant passes node updates that a pass goes by; matchLabels may name any label.
func relevant(e event.UpdateEvent) bool {
	o, n := e.ObjectOld.(*corev1.Node), e.ObjectNew.(*corev1.Node)
	return !maps.Equal(o.Labels, n.Labels) || nodes.IsKubeEdge(o) != nodes.IsKubeEdge(n) ||
		o.Annotations[edgev1.AnnotationNodeGroup] != n.Annotations[edgev1.AnnotationNodeGroup]
}
