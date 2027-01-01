package target

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// Kind is what a node is.
type Kind string

const (
	Edge     Kind = "2k8s-edge"
	KubeEdge Kind = "kubeedge"
	Core     Kind = "core"
	// OtherEdge has the role only, like a 2k8s-edge node without its label. It is no target.
	OtherEdge Kind = "other edge"
)

// KindOf tells by labels and the kubelet's version.
func KindOf(n *corev1.Node) Kind {
	_, edge := n.Labels[edgev1.LabelEdgeRole]
	switch {
	case nodes.IsEdge(n):
		return Edge
	case strings.Contains(n.Status.NodeInfo.KubeletVersion, "-kubeedge-"):
		return KubeEdge
	case edge:
		return OtherEdge
	}
	return Core
}

// Selection is which nodes a run wants.
type Selection struct {
	Kind  Kind
	Nodes []string // only these, if any
	Site  string   // only of this site, if set
	Lift  []string // keys of taints to take off beside that of the edge role
	// SiteLocal switches site-local endpoints on the nodes: on, off, or as-is.
	SiteLocal string
	// Least is how many nodes What needs.
	Least int
	What  string
}

// Plan is which nodes do what in a run.
type Plan struct {
	Selection
	Targets, Others []corev1.Node
	Runners         []string // core nodes that a pod of the runner's own may run on
	InSite          string
	Filtered        bool   // site-local endpoints are on during the run
	AutonomySeconds *int64 // the longest of the targets', nil without a limit
	Notes           []string
}

// TargetNames are sorted.
func (p *Plan) TargetNames() []string {
	var out []string
	for _, n := range p.Targets {
		out = append(out, n.Name)
	}
	slices.Sort(out)
	return out
}

// Choose picks the nodes of a run, or says why there can be none. It changes nothing.
func Choose(all []corev1.Node, o Selection) (*Plan, error) {
	for _, name := range o.Nodes {
		i := slices.IndexFunc(all, func(n corev1.Node) bool { return n.Name == name })
		if i < 0 {
			return nil, fmt.Errorf("no node %s", name)
		}
		if n := &all[i]; KindOf(n) != o.Kind {
			return nil, fmt.Errorf("node %s is of the kind %s, not %s", name, KindOf(n), o.Kind)
		} else if site := n.Labels[edgev1.LabelSite]; o.Site != "" && site != o.Site {
			return nil, fmt.Errorf("node %s is in the site %q, not %q", name, site, o.Site)
		} else if why := unusable(n, o.Lift); why != "" {
			return nil, fmt.Errorf("node %s cannot be used: %s", name, why)
		}
	}
	p := &Plan{Selection: o}
	sites := map[string][]string{}
	for _, n := range all {
		site := n.Labels[edgev1.LabelSite]
		wanted := KindOf(&n) == o.Kind && (len(o.Nodes) == 0 || slices.Contains(o.Nodes, n.Name)) && (o.Site == "" || site == o.Site)
		if wanted {
			if why := unusable(&n, o.Lift); why != "" {
				p.Notes = append(p.Notes, fmt.Sprintf("node %s is left out: %s", n.Name, why))
				wanted = false
			}
		}
		if !wanted {
			p.Others = append(p.Others, n)
			continue
		}
		p.Targets = append(p.Targets, n)
		sites[site] = append(sites[site], n.Name)
		p.InSite = site
	}
	if len(p.Targets) < o.Least {
		return nil, errors.New(strings.Join(append([]string{fmt.Sprintf("%s needs %d Ready %s nodes, the cluster has %d",
			o.What, o.Least, o.Kind, len(p.Targets))}, p.Notes...), "\n  "))
	}
	// The tests take one flat pod network for granted, and sites have none between them.
	if o.Kind == Core {
		p.InSite = ""
	} else if len(sites) > 1 {
		return nil, fmt.Errorf("the nodes are in %d sites, and the tests need all in one: choose with -site or -nodes: %v", len(sites), sites)
	}
	if o.Kind == Edge {
		if err := p.chooseSiteLocal(o.SiteLocal); err != nil {
			return nil, err
		}
	}
	p.AutonomySeconds = longestAutonomy(p.Targets)
	// A suite's own pod runs on a core node, not under test if there is one.
	if p.Runners = coreReady(p.Others); len(p.Runners) == 0 {
		p.Runners = coreReady(p.Targets)
	}
	return p, nil
}

// chooseSiteLocal finds whether the filter will be on, and refuses a mix.
func (p *Plan) chooseSiteLocal(flag string) error {
	p.Filtered = flag == "on"
	if flag == "as-is" {
		p.Filtered = siteLocal(&p.Targets[0])
		if slices.ContainsFunc(p.Targets, func(n corev1.Node) bool { return siteLocal(&n) != p.Filtered }) {
			return errors.New("site-local endpoints are on for some of the nodes and off for others: use -site-local")
		}
	}
	if p.Filtered && p.InSite == "" {
		return errors.New("the nodes are in no site, so each sees only its own endpoints: give them a site, or use -site-local=off")
	}
	return nil
}

func longestAutonomy(targets []corev1.Node) *int64 {
	var longest *int64
	for i := range targets {
		s := nodes.AutonomySeconds(&targets[i])
		if s == nil {
			return nil
		}
		if longest == nil || *s > *longest {
			longest = s
		}
	}
	return longest
}

// siteLocal reports whether a node filters endpoints: it does unless told not to.
func siteLocal(n *corev1.Node) bool {
	on, ok := nodes.SiteLocal(n)
	return on || !ok
}

func coreReady(all []corev1.Node) []string {
	var out []string
	for _, n := range all {
		if KindOf(&n) == Core && nodes.IsReady(&n) && !n.Spec.Unschedulable {
			out = append(out, n.Name)
		}
	}
	return out
}

// unusable says why a node cannot be a target, "" if it can.
func unusable(n *corev1.Node, lift []string) string {
	switch {
	case !nodes.IsReady(n):
		return "not Ready"
	case n.Spec.Unschedulable:
		return "cordoned"
	}
	for _, t := range n.Spec.Taints {
		if blocks(t) && !liftable(t, lift) {
			return fmt.Sprintf("taint %s (-lift-taint takes it off for the run)", t.ToString())
		}
	}
	return ""
}

// blocks reports whether a taint keeps ordinary pods off, as the tests' pods are.
func blocks(t corev1.Taint) bool { return t.Effect != corev1.TaintEffectPreferNoSchedule }

// liftable reports whether a taint is taken off target nodes. That of the edge role is; others may
// have a reason, as that of the control plane has.
func liftable(t corev1.Taint, lift []string) bool {
	return t.Key == edgev1.LabelEdgeRole || slices.Contains(lift, t.Key)
}

// PodReady reports whether a pod is Ready.
func PodReady(p *corev1.Pod) bool {
	return slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}
