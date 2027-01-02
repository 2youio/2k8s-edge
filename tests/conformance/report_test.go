package main

import (
	"bytes"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/utils/ptr"

	"github.com/2youio/2k8s-edge/tests/internal/results"
	"github.com/2youio/2k8s-edge/tests/internal/target"
)

// dryRun is what e2e.test v1.34.13 wrote for the profile conformance with --dry-run, less most of
// the tests that are no conformance tests.
func dryRun(t testing.TB) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/junit_dryrun.xml")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

const (
	slices2   = "[sig-network] EndpointSlice should support a Service with multiple ports specified in multiple EndpointSlices [Conformance]"
	proxy     = "[sig-network] Proxy version v1 should proxy through a service and a pod [Conformance]"
	token     = "[sig-auth] ServiceAccounts should mount an API token into pods [Conformance]"
	secret    = "[sig-storage] Secrets should be consumable from pods in volume [NodeConformance] [Conformance]"
	ephemeral = "[sig-node] Ephemeral Containers [NodeConformance] should update the ephemeral containers in an existing pod [Conformance]"
	basic     = "[sig-network] Services should serve a basic endpoint from pods [Conformance]"
)

// record is a finished run of the profile conformance whose results are in a directory, with some
// tests changed: failed, or not run.
func record(t *testing.T, m meta, changes map[string]results.Status) *run {
	t.Helper()
	dir := t.TempDir()
	p, _ := profileOf("conformance")
	m.Profile, m.Focus, m.Skip, m.Kubernetes = p.name, p.focus, p.skip, "v1.34.13"
	if m.Started.IsZero() {
		m.Started = time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	}
	m.Ended = m.Started.Add(time.Hour)
	if err := m.save(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, junitFile), dryRun(t), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := loadRun(dir)
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range changes {
		if r.results[name].Status != results.Passed {
			t.Fatalf("no test %s", name)
		}
		r.results[name] = results.Result{Status: s, Message: "why"}
	}
	return r
}

func edgeRun(nat bool) meta {
	m := meta{ID: "e", Cluster: "c", Target: target.Edge, SiteLocal: true, CoreReachesPods: "yes", Nodes: []string{"edge1", "edge2"}}
	if nat {
		m.CoreReachesPods = "no"
	}
	return m
}

// has reports whether a line of a section of the report names a test.
func has(report, heading, test string) bool {
	for s := range strings.SplitSeq(report, "\n## ") {
		if strings.HasPrefix(s, heading) {
			return strings.Contains(s, test)
		}
	}
	return false
}

func exceptions(t *testing.T) []exception {
	t.Helper()
	ex, err := loadExceptions()
	if err != nil {
		t.Fatal(err)
	}
	return ex
}

func TestReport(t *testing.T) {
	r := record(t, edgeRun(true), map[string]results.Status{secret: results.Failed, ephemeral: results.Failed, basic: results.NotRun})
	text, ok := report(r, exceptions(t))
	if ok {
		t.Error("the run passed")
	}
	for heading, test := range map[string]string{
		"Failures (1)":                   secret + ": why",
		"Not run (1)":                    basic + ": why",
		"Failures that are excepted (1)": ephemeral,
		"Exceptions no longer needed":    proxy + ": remove it",
		"Tests that KubeEdge's own conformance run leaves out": token + ": passed here, skipped by KubeEdge",
	} {
		if !has(text, heading, test) {
			t.Errorf("%q does not name %s:\n%s", heading, test, text)
		}
	}
	if !strings.Contains(text, "392 passed, 1 failed, 1 failed as excepted, 1 not run") {
		t.Errorf("counts:\n%s", text[:600])
	}

	// Only exceptions fail: good. With the conditions gone, the same results are not.
	r = record(t, edgeRun(true), map[string]results.Status{ephemeral: results.Failed, proxy: results.Failed})
	if text, ok = report(r, exceptions(t)); !ok {
		t.Errorf("exceptions fail the run:\n%s", text)
	}
	r.CoreReachesPods = "yes"
	if text, ok = report(r, exceptions(t)); ok || !has(text, "Failures (1)", proxy) {
		t.Errorf("an exception held without its condition:\n%s", text)
	}
	r.AutonomySeconds = ptr.To[int64](300)
	if text, ok = report(r, exceptions(t)); ok || !has(text, "Failures (2)", ephemeral) {
		t.Errorf("an exception held without its condition:\n%s", text)
	}
	r.CoreReachesPods, r.AutonomySeconds, r.Target = "no", nil, target.KubeEdge
	if text, ok = report(r, exceptions(t)); ok || !has(text, "Failures (2)", ephemeral) {
		t.Errorf("an exception held for KubeEdge nodes:\n%s", text)
	}
}

func TestReportGoneException(t *testing.T) {
	ex := []exception{{When: whenAutonomy, Reason: "r", Decision: "d", Tests: []string{"[sig-x] was here [Conformance]"}}}
	r := record(t, edgeRun(false), nil)
	if text, ok := report(r, ex); !ok || !has(text, "Exceptions for tests the suite does not have (1)", "was here") {
		t.Errorf("%t:\n%s", ok, text)
	}
	r.Profile = "quick"
	if text, ok := report(r, ex); !ok {
		t.Errorf("all of quick is there:\n%s", text)
	}
	delete(r.results, quickTests[0])
	if text, ok := report(r, ex); ok || !has(text, "Tests of the profile the suite does not have (1)", quickTests[0]) || !strings.Contains(text, " 1 not run") {
		t.Errorf("%t:\n%s", ok, text)
	}
	// Without results nothing can be said of the suite.
	r.results = nil
	if text, ok := report(r, ex); ok || strings.Contains(text, "was here") || !strings.Contains(text, "There are no results") {
		t.Errorf("%t:\n%s", ok, text)
	}
}

func TestSuiteSetUpFailed(t *testing.T) {
	r := record(t, edgeRun(false), nil)
	data := strings.Replace(string(dryRun(t)), `<testcase name="[SynchronizedBeforeSuite]" classname="Kubernetes e2e suite" status="passed"`,
		`<testcase name="[SynchronizedBeforeSuite]" classname="Kubernetes e2e suite" status="failed"`, 1)
	var err error
	if r.results, r.broken, err = results.Tests([]byte(data)); err != nil {
		t.Fatal(err)
	}
	if text, ok := report(r, nil); ok || !has(text, "The suite itself failed (1)", "[SynchronizedBeforeSuite] failed") {
		t.Errorf("%t:\n%s", ok, text)
	}
}

func TestCompare(t *testing.T) {
	core := meta{ID: "c1", Cluster: "c", Target: target.Core}
	edge := record(t, edgeRun(false), map[string]results.Status{secret: results.Failed, basic: results.Failed})
	coreRun := record(t, core, map[string]results.Status{basic: results.Failed})
	kubeEdge := record(t, meta{ID: "k", Cluster: "c", Target: target.KubeEdge}, map[string]results.Status{token: results.Failed, basic: results.Failed})
	text := compare([]*run{edge, kubeEdge, coreRun}, nil)
	for heading, test := range map[string]string{
		"Problems of the edge: failed in 1":    secret,
		"Problems of the cluster: failed in 1": basic,
		"Problems of the edge: failed in 2":    token,
		"Passed only in 1":                     token + ": failed: why",
		"Passed only in 2":                     secret,
	} {
		if !has(text, heading, test) {
			t.Errorf("%q does not name %s:\n%s", heading, test, text)
		}
	}
	if has(text, "Passed only in 1", basic) || strings.Contains(text, "not in 3") {
		t.Errorf("wrong pairs:\n%s", text)
	}
	if !strings.Contains(text, "| "+token+" | passed | failed | passed | skipped |") {
		t.Errorf("table:\n%s", text)
	}

	// What an exception expects is no news.
	nat := record(t, edgeRun(true), map[string]results.Status{proxy: results.Failed})
	if text = compare([]*run{nat, coreRun}, exceptions(t)); !has(text, "Excepted: failed in 1", proxy) || strings.Contains(text, "Problems of the edge") {
		t.Errorf("got\n%s", text)
	}

	// Core nodes of another cluster tell nothing.
	core.Cluster = "d"
	text = compare([]*run{edge, record(t, core, nil)}, nil)
	if !has(text, "Failed in 1", secret) || strings.Contains(text, "Problems of") {
		t.Errorf("got\n%s", text)
	}

	// The same nodes with the filter on and off.
	off := edgeRun(false)
	off.SiteLocal = false
	text = compare([]*run{record(t, edgeRun(false), map[string]results.Status{slices2: results.Failed}), record(t, off, nil)}, nil)
	if !has(text, "Passed only in 2, 2k8s-edge, site-local off", slices2) {
		t.Errorf("got\n%s", text)
	}
	if text = compare([]*run{coreRun, coreRun}, nil); strings.Contains(text, "Passed only") {
		t.Errorf("got\n%s", text)
	}
	if text = compare([]*run{record(t, off, nil), record(t, off, nil)}, nil); !strings.Contains(text, "Every test passed") {
		t.Errorf("got\n%s", text)
	}
}

// suites are the full names of the conformance tests of each Kubernetes version that CI tests.
func suites(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for l := range strings.Lines(suiteTSV) {
		_, name, _ := strings.Cut(strings.TrimSpace(l), "\t")
		out["1.34"] = append(out["1.34"], name)
	}
	for _, v := range []string{"1.35", "1.36", "1.37"} {
		data, err := os.ReadFile("testdata/suite-v" + v + ".txt")
		if err != nil {
			t.Fatal(err)
		}
		out[v] = strings.Split(strings.TrimSpace(string(data)), "\n")
	}
	return out
}

// Every name the runner knows is one conformance test of each version, and quick has just its own.
func TestNamesAreInTheSuites(t *testing.T) {
	sizes := map[string]int{}
	for v, names := range suites(t) {
		sizes[v] = len(names)
		full := map[string]string{}
		for _, name := range names {
			if other := full[untagged(name)]; other != "" {
				t.Errorf("%s: only tags tell these apart: %s, %s", v, name, other)
			}
			full[untagged(name)] = name
		}
		for _, e := range exceptions(t) {
			for _, name := range e.Tests {
				if !strings.Contains(name, "[Conformance]") {
					continue // see TestOtherExceptionsAreInTheSuites
				}
				if there := full[untagged(name)] != ""; there != e.expected(v) {
					t.Errorf("%s: %t that it has the test %s", v, there, name)
				}
			}
		}
		var want, got []string
		for _, name := range quickTests {
			want = append(want, full[untagged(name)])
		}
		chosen, err := selector(profiles["quick"].focus, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			if chosen("Kubernetes e2e suite " + name) { // as ginkgo has it
				got = append(got, name)
			}
		}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: quick chooses\n%s\nnot\n%s", v, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	if want := map[string]int{"1.34": 424, "1.35": 441, "1.36": 446, "1.37": 462}; !maps.Equal(sizes, want) {
		t.Errorf("tests %v", sizes)
	}
}

func TestUntagged(t *testing.T) {
	focus, err := selector(anyOf([]string{"[sig-x] A [Old] does (b,c) [NodeConformance] [Conformance]"}), "")
	if err != nil {
		t.Fatal(err)
	}
	for test, want := range map[string]bool{
		"[sig-x] A does (b,c) [Conformance] [NodeConformance]":     true,
		"[sig-x] [New] A does [Feature:X] (b,c) [Y] [Conformance]": true,
		"[sig-x] A does (b,c) [NodeConformance]":                   false,
		"[sig-x] A does (b,c) and d [Conformance]":                 false,
		"[sig-y] A does (b,c) [Conformance]":                       false,
	} {
		if focus(test) != want {
			t.Errorf("%s: chosen %t", test, !want)
		}
		if same := untagged(test) == "[sig-x] A does (b,c)"; want && !same {
			t.Errorf("%s: untagged %s", test, untagged(test))
		}
	}
}

func TestProfiles(t *testing.T) {
	dry, broken, err := results.Tests(dryRun(t))
	if err != nil || len(broken) > 0 {
		t.Fatal(err, broken)
	}
	chosen := map[string]func(string) bool{}
	for name, p := range profiles {
		if len(p.rules) > 0 {
			continue // see TestSIGs
		}
		f, err := selector(p.focus, p.skip)
		if err != nil {
			t.Fatal(err)
		}
		chosen[name] = f
	}
	for v, names := range suites(t) {
		count := map[string]int{}
		for _, name := range names {
			for p, chosen := range chosen {
				if chosen(name) {
					count[p]++
				}
			}
			if chosen["conformance"](name) == chosen["serial"](name) {
				t.Errorf("%s: in both or neither: %s", v, name)
			}
			if res, ok := dry[name]; v == "1.34" && (!ok || (res.Status == results.Passed) != chosen["conformance"](name)) {
				t.Errorf("ginkgo chose otherwise: %s", name)
			}
		}
		if want := map[string]int{"quick": len(quickTests), "conformance": len(names) - 29, "serial": 29}; !maps.Equal(count, want) {
			t.Errorf("%s: tests %v", v, count)
		}
	}
}

func TestKubeEdgeLeavesOut(t *testing.T) {
	count := map[string]int{}
	for _, name := range suites(t)["1.34"] {
		count[kubeEdgeLeavesOut(name)]++
	}
	if len(kubeEdgeSkips) != 23 || count["skipped"] != 27 || count["not built in"] != 158 {
		t.Errorf("%d entries, %v", len(kubeEdgeSkips), count)
	}
}

func TestExceptionsAreComplete(t *testing.T) {
	seen := map[condition][]string{}
	for i, e := range exceptions(t) {
		if conditions[e.When] == nil || e.Reason == "" || e.Decision == "" || len(e.Tests) == 0 {
			t.Errorf("exception %d lacks something: %+v", i+1, e)
		}
		for _, name := range e.Tests {
			if slices.Contains(seen[e.When], name) {
				t.Errorf("twice for %s: %s", e.When, name)
			}
			seen[e.When] = append(seen[e.When], name)
		}
	}
}

const junit = `<testsuites><testsuite>
<testcase name="[It] a [Conformance]" status="failed" time="1"><failure message="" type="failed">
no &lt;answer&gt;
more</failure><system-err>log</system-err></testcase>
<testcase name="[It] b" status="skipped" time="0"><skipped message="skipped - no time"></skipped></testcase>
<testcase name="[It] c" status="timedout" time="9"></testcase>
<testcase name="[It] d" status="passed" time="1"></testcase>
<testcase name="[ReportAfterSuite] x" status="failed" time="1"><failure message="failed"></failure></testcase>
</testsuite></testsuites>`

func TestFlags(t *testing.T) {
	good := []string{"-context", "dev", "-confirm-test-cluster", "dev", "-core-reaches-pods", "no"}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no context":     {[]string{"-target", "core"}, "-context is required"},
		"wrong confirm":  {[]string{"-context", "prod", "-confirm-test-cluster", "dev"}, "-confirm-test-cluster"},
		"pods unknown":   {good[:4], "-core-reaches-pods is required"},
		"serial":         {append(slices.Clone(good), "-profile", "serial"), "-allow-disruptive"},
		"profile":        {append(slices.Clone(good), "-profile", "x"), "unknown profile"},
		"target":         {append(slices.Clone(good), "-target", "x"), "unknown target"},
		"filter":         {append(slices.Clone(good), "-site-local", "x"), "-site-local"},
		"filter on core": {append(slices.Clone(good), "-target", "core", "-site-local", "off"), "only for 2k8s-edge"},
		"pause":          {append(slices.Clone(good), "-pause", "x"), "namespace/name"},
		"space":          {append(slices.Clone(good), "-e2e-arg", "a b"), "a space"},
		"extra":          {append(slices.Clone(good), "x"), "unexpected argument"},
	} {
		if _, err := parseRun(tc.args, io.Discard); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	o, err := parseRun(append(good, "-procs", "2", "-limit", "1m", "-nodes", "a,b", "-nodes", "c", "-e2e-arg", "--x=a,b"), io.Discard)
	if err != nil || o.profile.procs != 2 || o.profile.limit != time.Minute || !slices.Equal(o.nodes, []string{"a", "b", "c"}) || !slices.Equal(o.e2eArgs, []string{"--x=a,b"}) {
		t.Errorf("%+v, %v", o, err)
	}
	if profiles["quick"].procs == 2 {
		t.Error("the profile itself changed")
	}
}

func TestTable(t *testing.T) {
	old := record(t, edgeRun(false), map[string]results.Status{ephemeral: results.Failed, secret: results.Failed, basic: results.NotRun})
	newer := record(t, edgeRun(false), nil)
	newer.Kubernetes = "v1.37.0"
	tagged := newer.results[secret]
	delete(newer.results, secret)
	newer.results["[sig-storage] Secrets should be consumable from pods in volume [Conformance] [NodeConformance]"] = tagged
	delete(newer.results, token)
	text := table([]*run{old, newer}, exceptions(t))
	for _, want := range []string{
		"| Passed | v1.34.13 | v1.37.0 |\n|---|---|---|\n",
		"\n### sig-storage\n\n| Test | v1.34.13 | v1.37.0 |\n",
		"| Ephemeral Containers should update the ephemeral containers in an existing pod | failed, excepted | passed |",
		"| Secrets should be consumable from pods in volume | **failed** | passed |",
		"| Services should serve a basic endpoint from pods | not run | passed |",
		"| ServiceAccounts should mount an API token into pods | passed | – |",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	if got := strings.Count(text, "\n| ") - 2*strings.Count(text, "\n### "); got != 395 {
		t.Errorf("%d tests", got)
	}
}

func TestCommands(t *testing.T) {
	good := record(t, edgeRun(false), nil)
	bad := record(t, edgeRun(false), nil)
	if err := os.WriteFile(filepath.Join(bad.dir, junitFile), []byte(junit), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{nil, exitError, "usage"},
		{[]string{"x"}, exitError, "unknown command"},
		{[]string{"run", "-h"}, 0, "-confirm-test-cluster"},
		{[]string{"run"}, exitError, "-context is required"},
		{[]string{"clean-up"}, exitError, "-context is required"},
		{[]string{"images", "-profile", "quick"}, 0, "agnhost"},
		{[]string{"images", "-profile", "x"}, exitError, "unknown profile"},
		{[]string{"report", good.dir}, 0, "passed"},
		{[]string{"report", bad.dir}, exitFailed, "FAILED"},
		{[]string{"report"}, exitError, "one directory"},
		{[]string{"report", t.TempDir()}, exitError, metaFile},
		{[]string{"compare", good.dir, bad.dir}, 0, "Comparison of 2 runs"},
		{[]string{"table", good.dir}, 0, "| Passed | v1.34.13 |"},
		{[]string{"table"}, exitError, "1 or more"},
		{[]string{"compare", good.dir}, exitError, "2 or more"},
	} {
		var out bytes.Buffer
		if code := command(tc.args, nil, &out, &out); code != tc.code || !strings.Contains(out.String(), tc.want) {
			t.Errorf("%v: %d\n%s", tc.args, code, out.String())
		}
	}
	if _, err := os.Stat(filepath.Join(good.dir, "report.md")); err != nil {
		t.Error(err)
	}
}

func TestUnexpectedImages(t *testing.T) {
	got := profiles["quick"].unexpected([]string{testImages + "agnhost:9", "registry.k8s.io/pause:1", "localhost:5000/x", "example.org:5000/x"})
	if !slices.Equal(got, []string{"example.org:5000/x"}) {
		t.Errorf("got %v", got)
	}
}

func TestExceptionsOfVersions(t *testing.T) {
	e := exception{When: whenAlways, Since: "1.35", Until: "1.36"}
	e.Tests = []string{"[sig-x] a"}
	for v, want := range map[string]bool{"v1.34.11": false, "v1.35.0": true, "v1.36.9": true, "v1.37.0": false} {
		if e.expected(v) != want {
			t.Errorf("%s: %t", v, !want)
		}
		r := &run{meta: edgeRun(false), results: map[string]results.Result{"[sig-x] a": {Status: results.Passed}}, chosen: func(string) bool { return true }}
		r.Kubernetes = v
		if got := len(judge(r, []exception{e}).unneeded) == 1; got != want {
			t.Errorf("%s: %t that a test which passed no longer needs its exception", v, got)
		}
	}
}
