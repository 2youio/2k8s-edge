package main

import (
	"compress/gzip"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/2youio/2k8s-edge/tests/internal/results"
)

// others are the tests of a version's suite that are not conformance tests, of the SIGs with a profile, from a dry run.
func others(t *testing.T, version string) map[string]results.Result {
	t.Helper()
	f, err := os.Open("testdata/others-v" + version + ".txt.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]results.Result{}
	for name := range strings.Lines(string(data)) {
		out[strings.TrimSpace(name)] = results.Result{Status: results.NotRun, Message: "skipped"}
	}
	return out
}

// sigRun is a run of a SIG's profile in which each test passed that the profile has.
func sigRun(t *testing.T, name, version string) *run {
	t.Helper()
	p, err := profileOf(name)
	if err != nil {
		t.Fatal(err)
	}
	r := &run{meta: edgeRun(false), results: others(t, version)}
	r.Profile, r.Focus, r.Skip, r.Rules, r.Kubernetes = p.name, p.focus, p.skip, p.rules, "v"+version+".0"
	if r.chosen, err = selector(r.Focus, r.Skip); err != nil {
		t.Fatal(err)
	}
	for name := range r.results {
		if r.chosen(name) {
			r.results[name] = results.Result{Status: results.Passed}
		}
	}
	return r
}

func TestSIGs(t *testing.T) {
	got := map[string]int{}
	used := map[string]bool{}
	for _, version := range []string{"1.34", "1.37"} {
		for name, p := range profiles {
			if len(p.rules) == 0 {
				continue
			}
			r := sigRun(t, name, version)
			got[name+" "+version] = judge(r, nil).passed
			for reason := range leftOut(r) {
				used[reason] = true
			}
		}
	}
	want := map[string]int{"apps 1.34": 59, "apps 1.37": 61, "network 1.34": 86, "network 1.37": 91,
		"node 1.34": 178, "node 1.37": 356, "storage 1.34": 1155, "storage 1.37": 318}
	if !maps.Equal(got, want) {
		t.Errorf("tests %v", got)
	}
	for name, p := range profiles {
		for _, rule := range p.rules {
			if !used[rule.Reason] && !strings.HasPrefix(rule.Reason, "conformance tests") {
				t.Errorf("%s: no test is %s", name, rule.Reason)
			}
		}
	}
}

// Every exception that is not a conformance test is a test of the versions that need it.
func TestOtherExceptionsAreInTheSuites(t *testing.T) {
	for _, version := range []string{"1.34", "1.37"} {
		names := map[string]bool{}
		for name := range others(t, version) {
			names[untagged(name)] = true
		}
		for _, e := range exceptions(t) {
			for _, name := range e.Tests {
				if !strings.Contains(name, "[Conformance]") && e.expected(version) && !names[untagged(name)] {
					t.Errorf("%s has no test %s", version, name)
				}
			}
		}
	}
}

func TestReportOfSIG(t *testing.T) {
	r := sigRun(t, "apps", "1.37")
	const conformance = "[sig-apps] x [Conformance]"
	r.results[conformance] = results.Result{Status: results.NotRun, Message: "skipped"}
	var names []string
	for name := range r.results {
		if r.chosen(name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	r.results[names[0]] = results.Result{Status: results.NotRun, Message: "skipped - needs 3 nodes"}
	r.results[names[1]] = results.Result{Status: results.NotRun, Message: "skipped - needs 3 nodes"}
	text, ok := report(r, nil)
	if !ok || !has(text, "Left out by the tests themselves", "2: needs 3 nodes") || !has(text, "Left out by rule", "1: conformance tests") ||
		!strings.Contains(text, "# Kubernetes' tests beyond conformance of") {
		t.Errorf("good %t:\n%s", ok, text)
	}
	// Ginkgo gives no reason for a test it did not get to.
	r.results[names[2]] = results.Result{Status: results.NotRun, Message: "skipped"}
	r.results[names[3]] = results.Result{Status: results.Failed, Message: "why"}
	if text, ok = report(r, nil); ok || !has(text, "Not run", names[2]) || !has(text, "Failures", names[3]) {
		t.Errorf("good %t:\n%s", ok, text)
	}
	if text, ok = report(r, []exception{{When: whenAlways, Exception: results.Exception{Reason: "so", Decision: "D0", Tests: names[2:4]}}}); ok || !has(text, "Failures that are excepted", names[3]) {
		t.Errorf("good %t:\n%s", ok, text)
	}
	if got := table([]*run{r}, nil); !strings.Contains(got, "| `apps` | 1.37.0 | 57 | 2 | 0 | 2 |") {
		t.Error(got)
	}
	if got := table([]*run{r, {meta: edgeRun(false), results: map[string]results.Result{}}}, nil); !strings.Contains(got, "| `apps` |") || strings.Contains(got, "| `conformance` |") {
		t.Error(got)
	}
}
