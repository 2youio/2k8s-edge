package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// text builds a report in Markdown.
type text struct{ strings.Builder }

func (t *text) line(format string, a ...any) { fmt.Fprintf(t, format+"\n", a...) }

func either(cond bool, yes, no string) string {
	if cond {
		return yes
	}
	return no
}

// section writes a heading and its items, nothing if there are none.
func (t *text) section(items []string, heading string, a ...any) {
	if len(items) == 0 {
		return
	}
	t.line("\n## %s (%d)\n", fmt.Sprintf(heading, a...), len(items))
	for _, i := range items {
		t.line("- %s", i)
	}
}

// verdict sorts the results of a run by what they mean.
type verdict struct {
	passed                             int
	failures, excused, unneeded, unrun []string
	gone, missing                      []string
	kubeEdge                           []string
}

func (v *verdict) counts() string {
	return fmt.Sprintf("%d passed, %d failed, %d failed as excepted, %d not run", v.passed, len(v.failures), len(v.excused), len(v.unrun)+len(v.missing))
}

func judge(r *run, all []exception) *verdict {
	v := &verdict{}
	for _, name := range slices.Sorted(maps.Keys(r.results)) {
		if !r.chosen(name) {
			continue
		}
		res, ex := r.results[name], excused(all, &r.meta, name)
		switch {
		case res.status == passed:
			v.passed++
			if ex != nil {
				v.unneeded = append(v.unneeded, fmt.Sprintf("%s: remove it from exceptions.yaml (%s)", name, ex.When))
			}
		case res.status == failed && ex != nil:
			v.excused = append(v.excused, fmt.Sprintf("%s: %s (%s)", name, ex.Reason, ex.Decision))
		case res.status == failed:
			v.failures = append(v.failures, withMessage(name, res.message))
		default:
			v.unrun = append(v.unrun, withMessage(name, res.message))
		}
		if r.Target == kindCore {
			continue
		}
		if why := kubeEdgeLeavesOut(name); why != "" && why != notListed {
			v.kubeEdge = append(v.kubeEdge, fmt.Sprintf("%s: %s here, %s by KubeEdge", name, res.status, why))
		}
	}
	if len(r.results) == 0 {
		return v
	}
	there := map[string]bool{}
	for name := range r.results {
		if strings.Contains(name, "[Conformance]") {
			there[untagged(name)] = true
		}
	}
	if r.Profile == "quick" { // it goes by names, too
		for _, name := range quickTests {
			if !there[untagged(name)] {
				v.missing = append(v.missing, name)
			}
		}
	}
	for _, e := range all {
		if !e.expected(r.Kubernetes) {
			continue
		}
		for _, name := range e.Tests {
			if !there[untagged(name)] && !slices.Contains(v.gone, name) {
				v.gone = append(v.gone, name)
			}
		}
	}
	return v
}

// report tells what a run found, and whether it is good: complete, and no failure but the exceptions.
// A test of the profile that the suite does not have was not run, whatever ginkgo says.
func report(r *run, all []exception) (string, bool) {
	v := judge(r, all)
	ok := r.Stopped == "" && v.passed > 0 && len(v.failures)+len(v.unrun)+len(v.missing)+len(r.broken) == 0
	t := &text{}
	t.line("# Conformance of %s nodes: %s\n", r.Target, either(ok, "passed", "FAILED"))
	t.line("- run %s, profile %s, %s, Kubernetes %s", r.ID, r.Profile, r.Ended.Sub(r.Started).Round(time.Second), r.Kubernetes)
	t.line("- nodes: %s%s", strings.Join(r.Nodes, ", "), either(r.Site != "", ", site "+r.Site, ""))
	if r.Target == kind2k8sEdge {
		autonomy := "no limit"
		if r.AutonomySeconds != nil {
			autonomy = fmt.Sprintf("%d seconds", *r.AutonomySeconds)
		}
		t.line("- site-local endpoints: %s; autonomy: %s; core nodes reach the pods: %s", either(r.SiteLocal, "on", "off"), autonomy, r.CoreReachesPods)
	}
	t.line("- %s", v.counts())
	for _, node := range slices.Sorted(maps.Keys(r.PodsByNode)) {
		t.line("- %d test pods on %s", r.PodsByNode[node], node)
	}
	switch {
	case r.Stopped != "":
		t.line("\n**The run did not come to its end: %s.** The results are not complete.", r.Stopped)
	case len(r.results) == 0:
		t.line("\n**There are no results.**")
	}
	t.section(r.broken, "The suite itself failed")
	t.section(v.failures, "Failures")
	t.section(v.unrun, "Not run")
	t.section(v.excused, "Failures that are excepted")
	t.section(v.unneeded, "Exceptions no longer needed")
	t.section(v.gone, "Exceptions for tests the suite does not have")
	t.section(v.missing, "Tests of the profile the suite does not have")
	t.section(v.kubeEdge, "Tests that KubeEdge's own conformance run leaves out")
	t.section(r.Elsewhere, "Test pods on other nodes: bound there by their test, or a fault of the runner")
	t.section(r.Unlisted, "Images missing in the runner's list")
	t.section(r.Moved, "Platform pods that had moved to a target node, and were deleted there")
	t.section(r.Notes, "Notes")
	return t.String(), ok
}
