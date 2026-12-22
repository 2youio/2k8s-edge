package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// table lists every test of the runs, by SIG, with a column for each Kubernetes version. It is the
// second half of docs/conformance.md.
func table(runs []*run, all []exception) string {
	versions := map[string]bool{}
	cells := map[string]map[string]string{} // by name without tags, as the versions tag them differently
	total := map[string]map[string]int{}    // by SIG and version
	for _, r := range runs {
		versions[r.Kubernetes] = true
		for name, res := range r.results {
			if !r.chosen(name) {
				continue
			}
			cell := string(res.status)
			if res.status == failed {
				cell = either(excused(all, &r.meta, name) != nil, "failed, excepted", "**failed**")
			}
			test := untagged(name)
			sig, _, _ := strings.Cut(test, " ")
			if cells[test] == nil {
				cells[test] = map[string]string{}
			}
			if total[sig] == nil {
				total[sig] = map[string]int{}
			}
			cells[test][r.Kubernetes] = cell
			total[sig][r.Kubernetes]++
			if res.status == passed {
				total[sig]["passed "+r.Kubernetes]++
			}
		}
	}
	columns := slices.Sorted(maps.Keys(versions))
	head := strings.Join(columns, " | ") + " |\n|---|" + strings.Repeat("---|", len(columns))
	t := &text{}
	t.line("| Passed | %s", head)
	for _, sig := range slices.Sorted(maps.Keys(total)) {
		row := "| " + strings.Trim(sig, "[]") + " |"
		for _, v := range columns {
			row += fmt.Sprintf(" %d of %d |", total[sig]["passed "+v], total[sig][v])
		}
		t.line("%s", row)
	}
	last := ""
	for _, test := range slices.Sorted(maps.Keys(cells)) {
		sig, name, _ := strings.Cut(test, " ")
		if sig != last {
			t.line("\n### %s\n\n| Test | %s", strings.Trim(sig, "[]"), head)
			last = sig
		}
		row := "| " + strings.NewReplacer("|", `\|`, "<", "&lt;", "*", `\*`).Replace(name) + " |"
		for _, v := range columns {
			cell := cells[test][v]
			row += " " + either(cell != "", cell, "–") + " |"
		}
		t.line("%s", row)
	}
	return t.String()
}
