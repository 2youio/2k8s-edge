package main

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type status string

const (
	passed status = "passed"
	failed status = "failed"
	notRun status = "not run"
)

type result struct {
	status  status
	message string
}

// run is a finished run, as read from its directory.
type run struct {
	meta
	dir string
	// results holds every test of the suite by its full name, also those the profile left out.
	results map[string]result
	// broken are failures of the suite's own steps, before and after the tests.
	broken []string
	// chosen reports whether the profile has a test.
	chosen func(test string) bool
}

type junitCase struct {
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

func (c *junitCase) result() result {
	r := result{status: passed}
	switch {
	case len(c.Failures)+len(c.Errors) > 0:
		r.status = failed
		r.message = firstLine(append(c.Failures, c.Errors...)[0])
	case c.Skipped != nil:
		r.status, r.message = notRun, firstLine(*c.Skipped)
	case c.Status != "" && c.Status != "passed":
		r.status, r.message = failed, c.Status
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

// parseJUnit reads the report that e2e.test writes.
func parseJUnit(data []byte) (tests map[string]result, broken []string, err error) {
	var doc struct {
		Suites []struct {
			Cases []junitCase `xml:"testcase"`
		} `xml:"testsuite"`
	}
	if err = xml.Unmarshal(data, &doc); err != nil {
		return nil, nil, err
	}
	tests = map[string]result{}
	for _, s := range doc.Suites {
		for _, c := range s.Cases {
			r := c.result()
			if name, ok := strings.CutPrefix(c.Name, "[It] "); ok {
				tests[name] = r
			} else if r.status == failed {
				broken = append(broken, strings.TrimSpace(c.Name+" "+r.message))
			}
		}
	}
	if len(tests) == 0 {
		return nil, broken, errors.New("no tests in it")
	}
	return tests, broken, nil
}

func loadRun(dir string) (*run, error) {
	r := &run{dir: dir}
	data, err := os.ReadFile(filepath.Join(dir, metaFile))
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(data, &r.meta); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, metaFile), err)
	}
	if r.chosen, err = selector(r.Focus, r.Skip); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, metaFile), err)
	}
	data, err = os.ReadFile(filepath.Join(dir, junitFile))
	if errors.Is(err, fs.ErrNotExist) {
		return r, nil // the suite did not get as far as its results
	}
	if err != nil {
		return nil, err
	}
	if r.results, r.broken, err = parseJUnit(data); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, junitFile), err)
	}
	return r, nil
}

// title names a run in a comparison.
func (r *run) title() string {
	t := string(r.Target)
	if r.Target == kind2k8sEdge && !r.SiteLocal {
		t += ", site-local off"
	}
	if r.AutonomySeconds != nil {
		t += fmt.Sprintf(", autonomy %d s", *r.AutonomySeconds)
	}
	return t + ", " + r.Started.Format("2006-01-02 15:04")
}

func withMessage(s, message string) string {
	if message == "" {
		return s
	}
	return s + ": " + message
}
