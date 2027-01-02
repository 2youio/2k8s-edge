package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/2youio/2k8s-edge/tests/internal/results"
)

// table is the output of the command table: a line for each run of a SIG's profile, and the tests of the others.
func table(runs []*run, all []exception) string {
	var ofSIGs, rest []*run
	for _, r := range runs {
		if r.ofSIG() {
			ofSIGs = append(ofSIGs, r)
		} else {
			rest = append(rest, r)
		}
	}
	var out []string
	if len(ofSIGs) > 0 {
		out = append(out, sigTable(ofSIGs, all))
	}
	if len(rest) > 0 {
		out = append(out, testTable(rest, all))
	}
	return strings.Join(out, "\n")
}

// testTable lists every test of the runs, by SIG, with a column for each Kubernetes version. It is the
// second half of docs/conformance.md.
func testTable(runs []*run, all []exception) string {
	versions := map[string]bool{}
	cells := map[string]map[string]string{} // by name without tags, as the versions tag them differently
	total := map[string]map[string]int{}    // by SIG and version
	for _, r := range runs {
		versions[r.Kubernetes] = true
		for name, res := range r.results {
			if !r.chosen(name) {
				continue
			}
			cell := string(res.Status)
			if res.Status == results.Failed {
				cell = results.Either(excused(all, &r.meta, name) != nil, "failed, excepted", "**failed**")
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
			if res.Status == results.Passed {
				total[sig]["passed "+r.Kubernetes]++
			}
		}
	}
	columns := slices.Sorted(maps.Keys(versions))
	head := strings.Join(columns, " | ") + " |\n|---|" + strings.Repeat("---|", len(columns))
	t := &results.Text{}
	t.Line("| Passed | %s", head)
	for _, sig := range slices.Sorted(maps.Keys(total)) {
		row := "| " + strings.Trim(sig, "[]") + " |"
		for _, v := range columns {
			row += fmt.Sprintf(" %d of %d |", total[sig]["passed "+v], total[sig][v])
		}
		t.Line("%s", row)
	}
	last := ""
	for _, test := range slices.Sorted(maps.Keys(cells)) {
		sig, name, _ := strings.Cut(test, " ")
		if sig != last {
			t.Line("\n### %s\n\n| Test | %s", strings.Trim(sig, "[]"), head)
			last = sig
		}
		row := "| " + strings.NewReplacer("|", `\|`, "<", "&lt;", "*", `\*`).Replace(name) + " |"
		for _, v := range columns {
			cell := cells[test][v]
			row += " " + results.Either(cell != "", cell, "–") + " |"
		}
		t.Line("%s", row)
	}
	return t.String()
}
