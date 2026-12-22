package upgrade

import (
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

// group is one group of an upgrade.
type group struct {
	selector    string // as written; "" for the last group, of the nodes no other selects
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
		sel, err := labels.Parse(g.Selector)
		if err == nil && sel.Empty() {
			err = fmt.Errorf("it is empty")
		}
		if err != nil {
			return nil, &invalidGroups{edgev1.ReasonInvalidSelector,
				fmt.Sprintf("group %d: selector %q is not a valid label selector: %v", i+1, g.Selector, err)}
		}
		key := canonical(sel)
		if first, ok := seen[key]; ok {
			return nil, &invalidGroups{edgev1.ReasonDuplicate,
				fmt.Sprintf("group %d: selector %q repeats %q", i+1, g.Selector, first)}
		}
		seen[key] = g.Selector
		out = append(out, &group{selector: g.Selector, sel: sel, concurrency: g.GroupConcurrency()})
	}
	return append(out, &group{sel: labels.Everything(), concurrency: 1}), nil
}

// canonical spells a selector so that equal selectors compare equal.
func canonical(sel labels.Selector) string {
	reqs, _ := sel.Requirements()
	parts := make([]string, len(reqs))
	for i, r := range reqs {
		parts[i] = strings.Replace(r.String(), "==", "=", 1)
	}
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

// partition puts each node in the first group that selects it, in name order.
func partition(groups []*group, nodes []*corev1.Node) {
	nodes = slices.SortedFunc(slices.Values(nodes), func(a, b *corev1.Node) int { return strings.Compare(a.Name, b.Name) })
	for _, n := range nodes {
		i := slices.IndexFunc(groups, func(g *group) bool { return g.sel.Matches(labels.Set(n.Labels)) })
		groups[i].nodes = append(groups[i].nodes, n)
	}
}
