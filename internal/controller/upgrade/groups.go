package upgrade

import (
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

// group is one group of an upgrade; the last group has no selector.
type group struct {
	index       int
	selector    string
	sel         labels.Selector
	concurrency int
	nodes       []*corev1.Node
}

// invalidGroups explains why a group list is refused before any node.
type invalidGroups struct {
	reason, message string
}

// parseGroups parses the groups and appends the last group of unselected nodes.
func parseGroups(spec []edgev1.UpgradeGroup) ([]*group, *invalidGroups) {
	seen := map[string]string{}
	var out []*group
	for i, g := range spec {
		s := strings.TrimSpace(g.Selector)
		sel, err := labels.Parse(s)
		if s == "" || err != nil {
			msg := fmt.Sprintf("group %d: selector %q is not a valid label selector", i+1, g.Selector)
			if err != nil {
				msg += ": " + err.Error()
			}
			return nil, &invalidGroups{edgev1.ReasonInvalidSelector, msg}
		}
		key := canonical(sel)
		if first, ok := seen[key]; ok {
			return nil, &invalidGroups{edgev1.ReasonDuplicate,
				fmt.Sprintf("group %d: selector %q repeats %q", i+1, g.Selector, first)}
		}
		seen[key] = g.Selector
		out = append(out, &group{index: i, selector: g.Selector, sel: sel, concurrency: g.GroupConcurrency()})
	}
	return append(out, &group{index: len(spec), concurrency: 1}), nil
}

// canonical spells a selector so that equal selectors compare equal.
func canonical(sel labels.Selector) string {
	reqs, _ := sel.Requirements()
	parts := make([]string, len(reqs))
	for i, r := range reqs {
		op := r.Operator()
		if op == selection.DoubleEquals {
			op = selection.Equals
		}
		if c, err := labels.NewRequirement(r.Key(), op, r.ValuesUnsorted()); err == nil {
			parts[i] = c.String()
		} else {
			parts[i] = r.String()
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// partition puts each node in the first group that selects it, else in the last group.
func partition(groups []*group, nodes []*corev1.Node) {
	for _, n := range nodes {
		set := labels.Set(n.Labels)
		g := groups[len(groups)-1]
		for _, c := range groups[:len(groups)-1] {
			if c.sel.Matches(set) {
				g = c
				break
			}
		}
		g.nodes = append(g.nodes, n)
	}
	for _, g := range groups {
		sort.Slice(g.nodes, func(i, j int) bool { return g.nodes[i].Name < g.nodes[j].Name })
	}
}
