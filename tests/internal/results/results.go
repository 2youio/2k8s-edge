// Package results reads what test suites report, and writes reports in Markdown.
package results

import (
	"encoding/xml"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Status is how a test ended.
type Status string

const (
	Passed Status = "passed"
	Failed Status = "failed"
	NotRun Status = "not run"
)

// Result is that of one test.
type Result struct {
	Status  Status `json:"status"`
	Message string `json:"message,omitempty"`
}

// Exception lets tests fail, for a reason.
type Exception struct {
	Reason   string `json:"reason"`
	Decision string `json:"decision"`
	// Tests are full names.
	Tests []string `json:"tests"`
}

// testcase is a test as a JUnit file has it.
type testcase struct {
	Class    string      `xml:"classname,attr"`
	Name     string      `xml:"name,attr"`
	Status   string      `xml:"status,attr"`
	Skipped  *junitText  `xml:"skipped"`
	Errors   []junitText `xml:"error"`
	Failures []junitText `xml:"failure"`
}

type junitText struct {
	Message string `xml:"message,attr"`
	Text    string `xml:",chardata"`
}

// result says how the test ended.
func (c *testcase) result() Result {
	r := Result{Status: Passed}
	switch {
	case len(c.Failures)+len(c.Errors) > 0:
		r.Status = Failed
		r.Message = firstLine(append(c.Failures, c.Errors...)[0])
	case c.Skipped != nil:
		r.Status, r.Message = NotRun, firstLine(*c.Skipped)
	case c.Status != "" && c.Status != "passed":
		r.Status, r.Message = Failed, c.Status
	}
	return r
}

func firstLine(t junitText) string {
	for _, s := range []string{t.Message, t.Text} {
		for l := range strings.Lines(s) {
			if l = strings.TrimSpace(l); l != "" {
				// A copy, not to keep the whole text.
				return strings.Clone(strings.ToValidUTF8(l[:min(len(l), 300)], ""))
			}
		}
	}
	return ""
}

// suite is a testsuite or testsuites, which may hold others.
type suite struct {
	Cases  []testcase `xml:"testcase"`
	Suites []suite    `xml:"testsuite"`
}

// cases reads a JUnit file, whether its root is one suite or several.
func cases(data []byte) ([]testcase, error) {
	var root suite
	if err := xml.Unmarshal(data, &root); err != nil {
		return nil, err
	}
	var out []testcase
	var add func(suite)
	add = func(s suite) {
		out = append(out, s.Cases...)
		for _, s := range s.Suites {
			add(s)
		}
	}
	add(root)
	return out, nil
}

// ErrNoTests is for a file without any.
var ErrNoTests = errors.New("no tests in it")

// ginkgoNode is the name of a step of a ginkgo suite that is no test.
var ginkgoNode = regexp.MustCompile(`^\[((Synchronized)?(Before|After)Suite|Report|DeferCleanup)`)

// Tests reads a JUnit file, of ginkgo too: its tests by full name, and the failures of ginkgo's own steps.
func Tests(data []byte) (tests map[string]Result, broken []string, err error) {
	cases, err := cases(data)
	if err != nil {
		return nil, nil, err
	}
	tests = map[string]Result{}
	for _, c := range cases {
		name, r := c.Name, c.result()
		if test, ok := strings.CutPrefix(name, "[It] "); ok {
			name = test
		} else if ginkgoNode.MatchString(name) {
			if r.Status == Failed {
				broken = append(broken, strings.TrimSpace(name+" "+r.Message))
			}
			continue
		} else if c.Class != "" {
			name = c.Class + " " + name
		}
		Add(tests, name, r)
	}
	if len(tests) == 0 {
		return nil, broken, ErrNoTests
	}
	return tests, broken, nil
}

// Add adds a result. A test may be there twice, as with retries: one failure counts.
func Add(tests map[string]Result, name string, r Result) {
	if old, ok := tests[name]; !ok || old.Status != Failed {
		tests[name] = r
	}
}

// Text builds a report in Markdown.
type Text struct{ strings.Builder }

// Line writes a line.
func (t *Text) Line(format string, a ...any) { fmt.Fprintf(t, format+"\n", a...) }

// Section writes a heading and its items, nothing if there are none.
func (t *Text) Section(items []string, heading string, a ...any) {
	if len(items) == 0 {
		return
	}
	t.Line("\n## %s (%d)\n", fmt.Sprintf(heading, a...), len(items))
	for _, i := range items {
		t.Line("- %s", i)
	}
}

// Either returns yes or no.
func Either(cond bool, yes, no string) string {
	if cond {
		return yes
	}
	return no
}

// WithMessage puts a message after s, if there is one.
func WithMessage(s, message string) string {
	if message == "" {
		return s
	}
	return s + ": " + message
}
