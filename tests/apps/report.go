package main

import (
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/2youio/2k8s-edge/tests/internal/results"
	"github.com/2youio/2k8s-edge/tests/internal/target"
)

const (
	reportFile = "report.md"
	junitFile  = "report.xml"
)

// verdict is what became of one test, step or way.
type verdict struct {
	name    string
	way     string
	seconds float64
	results.Result
	excused *results.Exception // for a failure
	note    string
}

func (v *verdict) bad() bool { return v.Status == results.Failed && v.excused == nil }

func (v *verdict) String() string {
	s := results.WithMessage(v.name, v.Message)
	if v.note != "" {
		s += " (" + v.note + ")"
	}
	return strings.ReplaceAll(s, "\n", "; ") // it is an item of a list
}

func failure(message string) results.Result {
	return results.Result{Status: results.Failed, Message: message}
}

// judge lists all that a run did, in order. Tests of the suite count by their last try.
func judge(r *run) []*verdict {
	var out []*verdict
	if len(r.Passes) == 0 {
		return nil
	}
	p, core := r.Passes[0], (*pass)(nil)
	if len(r.Passes) > 1 {
		core = r.Passes[1]
	}
	add := func(v *verdict) *verdict {
		if v.Status == results.Failed {
			v.excused = r.app.excused(v.name)
		}
		out = append(out, v)
		return v
	}
	for _, way := range append([]string{"install"}, ways...) {
		if e := p.Errors[way]; e != "" {
			add(&verdict{name: way, way: way, Result: failure(e)})
		}
	}
	for _, s := range p.Steps {
		way, _, _ := strings.Cut(s.Name, ": ")
		res := results.Result{Status: results.Passed}
		if s.Error != "" {
			res = failure(s.Error)
		}
		add(&verdict{name: s.Name, way: way, seconds: s.Seconds, Result: res})
	}
	for _, b := range p.Broken {
		add(&verdict{name: "the suite itself", way: "suite", Result: failure(b)})
	}
	for _, name := range slices.Sorted(maps.Keys(p.Tests)) {
		v := add(&verdict{name: name, way: "suite", Result: p.final(name)})
		switch {
		case p.Tests[name].Status != results.Failed || v.excused != nil:
		case v.Status == results.Passed:
			v.note = "passed the second time; first: " + p.Tests[name].Message
		case r.Ended.IsZero() || p.Target == target.Core:
		case core == nil || core.Tests[name].Status == "" || core.final(name).Status == results.NotRun:
			v.note = "not known whether it fails on core nodes too"
		case core.final(name).Status == results.Passed:
			v.note = "on the edge only"
		default:
			v.note = "on core nodes too"
		}
	}
	return out
}

// outcome sums up a way, or the whole run for "".
func outcome(r *run, all []*verdict, way string) string {
	if len(r.Lacks) > 0 {
		return "skipped"
	}
	passed, excused := 0, 0
	for _, v := range all {
		if way != "" && v.way != way && v.way != "install" {
			continue
		}
		switch {
		case v.bad():
			return "FAILED"
		case v.excused != nil:
			excused++
		case v.Status == results.Passed:
			passed++
		}
	}
	switch {
	case passed+excused == 0 && way != "" && (!slices.Contains(r.Ways, way) || r.Stopped != ""):
		return "not run"
	case way != "" && r.Stopped != "":
		return "passed so far"
	case passed+excused == 0 || r.Stopped != "":
		return "FAILED"
	case excused > 0:
		return fmt.Sprintf("passed, %d excepted", excused)
	}
	return "passed"
}

// good reports whether each way of the run passed, or the cluster lacks what the app needs.
func good(r *run, all []*verdict) bool {
	if r.Stopped != "" {
		return false
	}
	return !slices.ContainsFunc(append([]string{""}, r.Ways...), func(w string) bool { return outcome(r, all, w) == "FAILED" })
}

func report(r *run) (string, bool) {
	all := judge(r)
	ok := good(r, all)
	t := &results.Text{}
	t.Line("# %s %s: %s\n", r.App, r.Version, results.Either(ok, outcome(r, all, ""), "FAILED"))
	t.Line("- run %s, %s, Kubernetes %s%s", r.ID, r.Ended.Sub(r.Started).Round(time.Second), r.Kubernetes, results.Either(r.Edge != "", ", 2k8s-edge "+r.Edge, ""))
	for _, p := range r.Passes {
		t.Line("- %s nodes: %s%s", p.Target, strings.Join(p.Nodes, ", "), results.Either(p.Site != "", ", site "+p.Site, ""))
		for _, node := range slices.Sorted(maps.Keys(p.PodsByNode)) {
			t.Line("  - %d pods on %s", p.PodsByNode[node], node)
		}
	}
	for _, w := range r.Ways {
		t.Line("- %s: %s", w, outcome(r, all, w))
	}
	for _, l := range r.Left {
		t.Line("- not run: %s", l)
	}
	for _, l := range r.Lacks {
		t.Line("- skipped: the cluster lacks %s", l)
	}
	if r.Stopped != "" {
		t.Line("\n**The run did not come to its end: %s.** The results are not complete.", r.Stopped)
	}
	var failures, excused, second, unrun, unreached []string
	gone := map[string]bool{}
	for _, e := range r.app.Exceptions {
		for _, name := range e.Tests {
			gone[name] = true
		}
	}
	var unneeded []string
	for _, v := range all {
		switch {
		case v.bad():
			failures = append(failures, v.String())
		case v.excused != nil:
			excused = append(excused, fmt.Sprintf("%s: %s (%s)", v.name, v.excused.Reason, v.excused.Decision))
		case v.Status == results.NotRun:
			unrun = append(unrun, v.String())
		case v.note != "":
			second = append(second, v.String())
		}
		if v.Status == results.Passed && r.app.excused(v.name) != nil {
			unneeded = append(unneeded, v.name)
		}
		delete(gone, v.name)
	}
	t.Section(failures, "Failures")
	if len(r.Passes) > 0 && len(r.Passes[0].Steps) > 0 {
		t.Line("\n## Steps\n\n| Step | | Works after | Longest time without an answer |\n|---|---|---|---|")
		for _, s := range r.Passes[0].Steps {
			t.Line("| %s | %s | %.0f s | %s |", s.Name, results.Either(s.Error == "", "passed", "failed"), s.Seconds, results.Either(s.Gap > 0, fmt.Sprintf("%.0f s", s.Gap), ""))
			if len(s.Unreached) > 0 {
				unreached = append(unreached, s.Name+": clients on "+strings.Join(s.Unreached, ", "))
			}
		}
	}
	t.Section(unreached, "No answer on other nodes, as pods that restart offline have new addresses")
	t.Section(second, "Passed the second time")
	t.Section(excused, "Failures that are excepted")
	t.Section(unneeded, "Exceptions no longer needed")
	if len(r.Left)+len(r.Lacks) == 0 && len(r.Ways) == len(r.app.ways()) && r.Stopped == "" {
		t.Section(slices.Sorted(maps.Keys(gone)), "Exceptions for tests there are not")
	}
	if r.app.Suite != nil && slices.Contains(r.Ways, "suite") {
		var skipped []string
		for _, s := range r.app.Suite.Skip {
			skipped = append(skipped, s.Tests+": "+s.Reason)
		}
		t.Section(skipped, "Left out of the suite")
	}
	t.Section(unrun, "Skipped by the suite")
	for _, p := range r.Passes {
		t.Section(p.Elsewhere, "Pods of the app on other than the %s nodes", p.Target)
	}
	notes := slices.Clone(r.Notes)
	if len(r.Passes) > 1 {
		for _, way := range slices.Sorted(maps.Keys(r.Passes[1].Errors)) {
			notes = append(notes, "on core nodes: "+way+": "+r.Passes[1].Errors[way])
		}
	}
	t.Section(notes, "Notes")
	return t.String(), ok
}

type junitCase struct {
	Class   string        `xml:"classname,attr"`
	Name    string        `xml:"name,attr"`
	Seconds float64       `xml:"time,attr"`
	Failure *junitMessage `xml:"failure,omitempty"`
	Skipped *junitMessage `xml:"skipped,omitempty"`
}

type junitMessage struct {
	Message string `xml:"message,attr"`
}

type junitSuite struct {
	XMLName  xml.Name    `xml:"testsuite"`
	Name     string      `xml:"name,attr"`
	Tests    int         `xml:"tests,attr"`
	Failures int         `xml:"failures,attr"`
	Skipped  int         `xml:"skipped,attr"`
	Cases    []junitCase `xml:"testcase"`
}

// junit is the whole run as one suite, for CI. What is excepted is skipped there.
func junit(r *run) ([]byte, error) {
	s := junitSuite{Name: r.App}
	add := func(way, name string, seconds float64, failure, skipped string) {
		c := junitCase{Class: r.App + "." + way, Name: name, Seconds: seconds}
		switch {
		case failure != "":
			c.Failure = &junitMessage{failure}
			s.Failures++
		case skipped != "":
			c.Skipped = &junitMessage{skipped}
			s.Skipped++
		}
		s.Tests++
		s.Cases = append(s.Cases, c)
	}
	for _, l := range r.Lacks {
		add("needs", l, 0, "", "the cluster lacks it")
	}
	for _, l := range r.Left {
		way, why, _ := strings.Cut(l, ": ")
		add(way, way, 0, "", why)
	}
	for _, v := range judge(r) {
		switch {
		case v.bad():
			add(v.way, v.name, v.seconds, results.WithMessage(results.Either(v.note != "", v.note, "failed"), v.Message), "")
		case v.excused != nil:
			add(v.way, v.name, v.seconds, "", "excepted: "+v.excused.Reason)
		case v.Status == results.NotRun:
			add(v.way, v.name, v.seconds, "", "skipped: "+v.Message)
		default:
			add(v.way, v.name, v.seconds, "", "")
		}
	}
	if r.Stopped != "" {
		add("run", "the run comes to its end", 0, r.Stopped, "")
	}
	data, err := xml.MarshalIndent(s, "", "  ")
	return append([]byte(xml.Header), append(data, '\n')...), err
}

// writeReport prints the report of a run, and keeps it beside the results, also as JUnit.
func writeReport(r *run, stdout io.Writer) (bool, error) {
	text, ok := report(r)
	fmt.Fprint(stdout, text)
	if err := os.WriteFile(filepath.Join(r.dir, reportFile), []byte(text), 0o644); err != nil {
		return false, err
	}
	data, err := junit(r)
	if err != nil {
		return false, err
	}
	return ok, os.WriteFile(filepath.Join(r.dir, junitFile), data, 0o644)
}

// table has a line for each run, for docs/apps.md.
func table(runs []*run) string {
	t := &results.Text{}
	t.Line("| App | Version | Smoke | Outage | Suite | 2k8s-edge | Kubernetes |\n|---|---|---|---|---|---|---|")
	for _, r := range runs {
		all := judge(r)
		row := "| " + r.App + " | " + r.Version
		for _, w := range ways {
			cell := "–"
			if r.app.has(w) {
				cell = outcome(r, all, w)
			}
			if w == "suite" {
				if n := tests(all); n > 0 {
					cell += fmt.Sprintf(", %d tests", n)
				}
			}
			row += " | " + cell
		}
		t.Line("%s | %s | %s |", row, r.Edge, r.Kubernetes)
	}
	return t.String()
}

// tests counts those of the suite that were run.
func tests(all []*verdict) (n int) {
	for _, v := range all {
		if v.way == "suite" && v.Status != results.NotRun {
			n++
		}
	}
	return n
}
