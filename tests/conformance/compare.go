package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// compare shows two or more runs side by side.
func compare(runs []*run, all []exception) string {
	t := &text{}
	t.line("# Comparison of %d runs\n", len(runs))
	for i, r := range runs {
		t.line("%d. %s: %s, Kubernetes %s, run %s: %s%s", i+1, r.title(), r.Profile, r.Kubernetes, r.ID, judge(r, all).counts(),
			either(r.Stopped != "", "; it did not come to its end", ""))
	}
	for i, r := range runs {
		if r.Target != kindCore {
			blame(t, i+1, r, runs, all)
		}
	}
	for i, a := range runs {
		for j, b := range runs[i+1:] {
			// blame has the pairs with core nodes.
			if (a.Target == kindCore) == (b.Target == kindCore) {
				t.section(onlyIn(a, b), "Passed only in %d, %s, not in %d", i+1, a.title(), i+j+2)
				t.section(onlyIn(b, a), "Passed only in %d, %s, not in %d", i+j+2, b.title(), i+1)
			}
		}
	}
	matrix(t, runs)
	return t.String()
}

// blame tells failures of edge nodes from those the core nodes of the same cluster have too.
func blame(t *text, number int, r *run, runs []*run, all []exception) {
	var edge, cluster, excepted, unknown []string
	for _, name := range slices.Sorted(maps.Keys(r.results)) {
		if r.results[name].status != failed {
			continue
		}
		ok, bad := false, false
		for _, c := range runs {
			if c.Target == kindCore && c.Cluster == r.Cluster && c.Kubernetes == r.Kubernetes {
				ok = ok || c.results[name].status == passed
				bad = bad || c.results[name].status == failed
			}
		}
		switch {
		case bad:
			cluster = append(cluster, name)
		case excused(all, &r.meta, name) != nil:
			excepted = append(excepted, name)
		case ok:
			edge = append(edge, name)
		default:
			unknown = append(unknown, name)
		}
	}
	t.section(edge, "Problems of the edge: failed in %d, %s, passed on core nodes", number, r.title())
	t.section(cluster, "Problems of the cluster: failed in %d, %s, and on core nodes", number, r.title())
	t.section(excepted, "Excepted: failed in %d, %s, as exceptions.yaml expects", number, r.title())
	t.section(unknown, "Failed in %d, %s, with no run on core nodes of the cluster to tell why", number, r.title())
}

// onlyIn lists the tests that a passes and b fails or, with the same choice of tests, did not run.
func onlyIn(a, b *run) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(a.results)) {
		other, there := b.results[name]
		if a.results[name].status != passed || !there || other.status == passed || !b.chosen(name) {
			continue
		}
		out = append(out, withMessage(name+": "+string(other.status), other.message))
	}
	return out
}

// matrix is a table of the tests that did not pass in every run that chose them.
func matrix(t *text, runs []*run) {
	all := map[string]bool{}
	for _, r := range runs {
		for name, res := range r.results {
			if res.status != passed && r.chosen(name) {
				all[name] = true
			}
		}
	}
	if len(all) == 0 {
		t.line("\nEvery test passed in every run that chose it.")
		return
	}
	t.line("\n## Results that are not all passes (%d)\n", len(all))
	head, rule := "| Test |", "|---|"
	for i := range runs {
		head += fmt.Sprintf(" %d |", i+1)
		rule += "---|"
	}
	t.line("%s KubeEdge's own run |\n%s---|", head, rule)
	for _, name := range slices.Sorted(maps.Keys(all)) {
		row := "| " + strings.ReplaceAll(name, "|", `\|`) + " |"
		for _, r := range runs {
			res, there := r.results[name]
			cell := string(res.status)
			if !there || !r.chosen(name) {
				cell = "–"
			}
			row += " " + cell + " |"
		}
		why := kubeEdgeLeavesOut(name)
		if why == "" {
			why = "has it"
		}
		t.line("%s %s |", row, why)
	}
}
