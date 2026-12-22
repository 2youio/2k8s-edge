package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// kind is what a node is.
type kind string

const (
	kind2k8sEdge kind = "2k8s-edge"
	kindKubeEdge kind = "kubeedge"
	kindCore     kind = "core"
	// kindOtherEdge has the role only, like a 2k8s-edge node without its label. It is no target.
	kindOtherEdge kind = "other edge"

	labelEdgeRole = "node-role.kubernetes.io/edge"
)

func kindOf(n *corev1.Node) kind {
	_, edge := n.Labels[labelEdgeRole]
	switch {
	case nodes.IsEdge(n):
		return kind2k8sEdge
	case strings.Contains(n.Status.NodeInfo.KubeletVersion, "-kubeedge-"):
		return kindKubeEdge
	case edge:
		return kindOtherEdge
	}
	return kindCore
}

// plan is which nodes do what in a run.
type plan struct {
	targets, others []corev1.Node
	suite           []string // core nodes the suite's own pod may run on
	site            string
	siteLocal       bool
	autonomySeconds *int64 // the longest of the targets', nil without a limit
	notes           []string
}

func (p *plan) targetNames() []string {
	var out []string
	for _, n := range p.targets {
		out = append(out, n.Name)
	}
	slices.Sort(out)
	return out
}

// choose picks the nodes of a run, or says why there can be none. It changes nothing.
func choose(all []corev1.Node, o options) (*plan, error) {
	for _, name := range o.nodes {
		i := slices.IndexFunc(all, func(n corev1.Node) bool { return n.Name == name })
		if i < 0 {
			return nil, fmt.Errorf("no node %s", name)
		}
		if n := &all[i]; kindOf(n) != o.target {
			return nil, fmt.Errorf("node %s is of the kind %s, not %s", name, kindOf(n), o.target)
		} else if site := n.Labels[edgev1.LabelSite]; o.site != "" && site != o.site {
			return nil, fmt.Errorf("node %s is in the site %q, not %q", name, site, o.site)
		} else if why := unusable(n, o.lift); why != "" {
			return nil, fmt.Errorf("node %s cannot be used: %s", name, why)
		}
	}
	p := &plan{}
	sites := map[string][]string{}
	for _, n := range all {
		site := n.Labels[edgev1.LabelSite]
		wanted := kindOf(&n) == o.target && (len(o.nodes) == 0 || slices.Contains(o.nodes, n.Name)) && (o.site == "" || site == o.site)
		if wanted {
			if why := unusable(&n, o.lift); why != "" {
				p.notes = append(p.notes, fmt.Sprintf("node %s is left out: %s", n.Name, why))
				wanted = false
			}
		}
		if !wanted {
			p.others = append(p.others, n)
			continue
		}
		p.targets = append(p.targets, n)
		sites[site] = append(sites[site], n.Name)
		p.site = site
	}
	if len(p.targets) < o.profile.minNodes {
		return nil, errors.New(strings.Join(append([]string{fmt.Sprintf("the profile %s needs %d Ready %s nodes, the cluster has %d",
			o.profile.name, o.profile.minNodes, o.target, len(p.targets))}, p.notes...), "\n  "))
	}
	// The tests take one flat pod network for granted, and sites have none between them.
	if o.target == kindCore {
		p.site = ""
	} else if len(sites) > 1 {
		return nil, fmt.Errorf("the nodes are in %d sites, and the tests need all in one: choose with -site or -nodes: %v", len(sites), sites)
	}
	if o.target == kind2k8sEdge {
		if err := p.chooseSiteLocal(o.siteLocal); err != nil {
			return nil, err
		}
	}
	p.autonomySeconds = longestAutonomy(p.targets)
	// The suite's own pod runs on a core node, not under test if there is one.
	if p.suite = coreReady(p.others); len(p.suite) == 0 {
		p.suite = coreReady(p.targets)
	}
	if len(p.suite) == 0 {
		return nil, errors.New("no Ready core node to run the suite itself on")
	}
	return p, nil
}

// chooseSiteLocal finds whether the filter will be on, and refuses a mix.
func (p *plan) chooseSiteLocal(flag string) error {
	p.siteLocal = flag == "on"
	if flag == "as-is" {
		p.siteLocal = siteLocal(&p.targets[0])
		if slices.ContainsFunc(p.targets, func(n corev1.Node) bool { return siteLocal(&n) != p.siteLocal }) {
			return errors.New("site-local endpoints are on for some of the nodes and off for others: use -site-local")
		}
	}
	if p.siteLocal && p.site == "" {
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
		if kindOf(&n) == kindCore && nodes.IsReady(&n) && !n.Spec.Unschedulable {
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
	return t.Key == labelEdgeRole || slices.Contains(lift, t.Key)
}
