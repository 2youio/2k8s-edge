package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/2youio/2k8s-edge/tests/internal/results"
	"github.com/2youio/2k8s-edge/tests/internal/target"
)

// verdict sorts the results of a run by what they mean.
type verdict struct {
	passed                             int
	failures, excused, unneeded, unrun []string
	gone, missing                      []string
	kubeEdge                           []string
	// own are the reasons of tests of a SIG's profile that left themselves out.
	own map[string]int
}

func (v *verdict) counts() string {
	return fmt.Sprintf("%d passed, %d failed, %d failed as excepted, %d not run", v.passed, len(v.failures), len(v.excused), len(v.unrun)+len(v.missing))
}

func judge(r *run, all []exception) *verdict {
	v := &verdict{own: map[string]int{}}
	for _, name := range slices.Sorted(maps.Keys(r.results)) {
		if !r.chosen(name) {
			continue
		}
		res, ex := r.results[name], excused(all, &r.meta, name)
		switch {
		case res.Status == results.Passed:
			v.passed++
			if ex != nil && ex.expected(r.Kubernetes) {
				v.unneeded = append(v.unneeded, fmt.Sprintf("%s: remove it from exceptions.yaml (%s)", name, ex.When))
			}
		case res.Status == results.Failed && ex != nil:
			v.excused = append(v.excused, fmt.Sprintf("%s: %s (%s)", name, ex.Reason, ex.Decision))
		case res.Status == results.Failed:
			v.failures = append(v.failures, results.WithMessage(name, res.Message))
		default:
			// Ginkgo gives no reason for the tests that it left out.
			if why, ok := strings.CutPrefix(res.Message, "skipped - "); ok && r.ofSIG() {
				v.own[why]++
				continue
			}
			v.unrun = append(v.unrun, results.WithMessage(name, res.Message))
		}
		if r.Target == target.Core {
			continue
		}
		if why := kubeEdgeLeavesOut(name); why != "" && why != notListed {
			v.kubeEdge = append(v.kubeEdge, fmt.Sprintf("%s: %s here, %s by KubeEdge", name, res.Status, why))
		}
	}
	if len(r.results) == 0 {
		return v
	}
	there, chosen := map[string]bool{}, map[string]bool{} // without tags
	for name := range r.results {
		plain := untagged(name)
		there[plain] = true
		chosen[plain] = chosen[plain] || r.chosen(name)
	}
	if r.Profile == "quick" { // it goes by names, too
		for _, name := range quickTests {
			if !chosen[untagged(name)] {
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
	t := &results.Text{}
	what := results.Either(r.ofSIG(), "Kubernetes' tests beyond conformance", "Conformance")
	t.Line("# %s of %s nodes: %s\n", what, r.Target, results.Either(ok, "passed", "FAILED"))
	t.Line("- run %s, profile %s, %s, Kubernetes %s", r.ID, r.Profile, r.Ended.Sub(r.Started).Round(time.Second), r.Kubernetes)
	t.Line("- nodes: %s%s", strings.Join(r.Nodes, ", "), results.Either(r.Site != "", ", site "+r.Site, ""))
	if r.Target == target.Edge {
		autonomy := "no limit"
		if r.AutonomySeconds != nil {
			autonomy = fmt.Sprintf("%d seconds", *r.AutonomySeconds)
		}
		t.Line("- site-local endpoints: %s; autonomy: %s; core nodes reach the pods: %s", results.Either(r.SiteLocal, "on", "off"), autonomy, r.CoreReachesPods)
	}
	t.Line("- %s", v.counts())
	for _, node := range slices.Sorted(maps.Keys(r.PodsByNode)) {
		t.Line("- %d test pods on %s", r.PodsByNode[node], node)
	}
	switch {
	case r.Stopped != "":
		t.Line("\n**The run did not come to its end: %s.** The results are not complete.", r.Stopped)
	case len(r.results) == 0:
		t.Line("\n**There are no results.**")
	}
	t.Section(r.broken, "The suite itself failed")
	t.Section(v.failures, "Failures")
	t.Section(v.unrun, "Not run")
	t.Section(v.excused, "Failures that are excepted")
	t.Section(v.unneeded, "Exceptions no longer needed")
	t.Section(v.gone, "Exceptions for tests the suite does not have")
	t.Section(v.missing, "Tests of the profile the suite does not have")
	t.Section(counted(leftOut(r)), "Left out by rule")
	t.Section(counted(v.own), "Left out by the tests themselves")
	t.Section(v.kubeEdge, "Tests that KubeEdge's own conformance run leaves out")
	t.Section(r.Elsewhere, "Test pods on other nodes: bound there by their test, or a fault of the runner")
	t.Section(r.Unlisted, "Images missing in the runner's list")
	t.Section(r.Moved, "Platform pods that had moved to a target node, and were deleted there")
	t.Section(r.Notes, "Notes")
	return t.String(), ok
}
