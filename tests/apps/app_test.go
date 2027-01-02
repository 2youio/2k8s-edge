package main

import (
	"bytes"
	"encoding/xml"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/2youio/2k8s-edge/tests/internal/results"
)

func TestCorpus(t *testing.T) {
	for _, dir := range []string{"corpus", "testdata/broken"} {
		if apps, err := loadApps(dir, nil); err != nil || len(apps) == 0 {
			t.Errorf("%s: %d apps, %v", dir, len(apps), err)
		}
	}
}

func TestAppFileIsChecked(t *testing.T) {
	w := &world{T: t, corpus: t.TempDir()}
	for name, tc := range map[string]struct{ old, by, want string }{
		"unknown field":      {"machine: ci", "machine: ci\nnode: 2", `unknown field "node"`},
		"other name":         {"name: shop", "name: shops", "is not that of the directory"},
		"latest":             {"version: 1.0.0", "version: latest", "not pinned"},
		"range":              {"version: 1.0.0", "version: ^1.0", "not pinned"},
		"branch":             {"33474b711d73750e9b912e0a4f5daf22cb9aff4d", "main", "not pinned"},
		"machine":            {"machine: ci", "machine: small", "not ci or big"},
		"need":               {"machine: ci", "machine: ci\nneeds: [gpu]", `unknown need "gpu"`},
		"all namespaces":     {"shop-*", "'*'", "bad pattern"},
		"nothing to install": {"[{script: install.sh}]", "[]", "nothing to install"},
		"two in one step":    {"{script: install.sh}", "{script: install.sh, manifest: x.yaml}", "not one of"},
		"chart without sum":  {"{script: install.sh}", "{chart: oci://x/y, version: 1.0.0}", "sha256: not pinned"},
		"chart and repo":     {"{script: install.sh}", "{chart: oci://x/y, repo: https://z, version: 1.0.0}", "either oci:// or a repo"},
		"URL without sum":    {"{script: install.sh}", "{manifest: https://x/y.yaml}", "sha256: not pinned"},
		"no such script":     {"{script: install.sh}", "{script: ../../x.sh}", "no file ../../x.sh"},
		"no limit":           {", limit: 1m", "", "limit of the suite"},
		"image by tag":       {"example.org/suite" + fakeDigest, "example.org/suite:1", "image of the suite: not pinned"},
		"no such image":      {"example.org/suite" + fakeDigest, "rust", `no "rust" in images`},
		"client by tag":      {"example.org/curl" + fakeDigest, "example.org/curl:1", "image of the client: not pinned"},
		"skip":               {", limit: 1m", ", limit: 1m, skip: [{tests: '(', reason: x}]", "needs a regular expression"},
		"workload":           {"deploy/shop", "pod/shop", "is not [namespace/]deploy|sts|ds/name"},
		"client alone":       {"smoke: smoke.sh", "", "a client without smoke"},
		"no change":          {", change: change.sh", "", "change is missing"},
		"image of nowhere":   {"machine: ci", "machine: ci\nimages: [rust]", `no "rust" in images`},
		"pod without image":  {"run: suite.sh", "run: suite.sh, pod: true", "needs the name of a directory"},
		"no common script":   {"change: change.sh", "change: common/x.sh", "no file common/x.sh"},
		"empty exception":    {"machine: ci", "machine: ci\nexceptions: [{tests: [x], reason: y}]", "needs tests, a reason and a decision"},
		"two exceptions":     {"machine: ci", "machine: ci\nexceptions: [{tests: [x, x], reason: y, decision: D1}]", "two exceptions for x"},
	} {
		w.app("shop", replaced(t, appYAML, tc.old, tc.by))
		if _, err := loadApp(filepath.Join(w.corpus, "shop")); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v", name, err)
		}
	}
	if _, err := loadApps(w.corpus, []string{"none"}); err == nil || !strings.Contains(err.Error(), "no app none") {
		t.Errorf("error %v", err)
	}
}

func TestFlags(t *testing.T) {
	good := []string{"-context", "dev", "-confirm-test-cluster", "dev"}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "-context is required"},
		{[]string{"-context", "dev"}, "if \"dev\" is a cluster for testing"},
		{append(good, "-target", "all"), "unknown target"},
		{append(good, "-target", "core", "-link", "x"), "-link is only for"},
		{append(good, "-ways", "outage"), "no -link"},
		{append(good, "-ways", "suites"), `unknown "suites"`},
		{append(good, "-has", "gpu"), `unknown "gpu"`},
		{append(good, "-pause", "x"), "not namespace/name"},
	} {
		if _, err := parseRun(tc.args, io.Discard); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: error %v", tc.args, err)
		}
	}
	o, err := parseRun(append(good, "-ways", "smoke,suite", "one", "two"), io.Discard)
	if err != nil || len(o.ways) != 2 || !slices.Equal(o.apps, []string{"one", "two"}) {
		t.Errorf("%+v, %v", o, err)
	}
}

func TestCommands(t *testing.T) {
	w := &world{T: t, corpus: t.TempDir()}
	w.app("shop", appYAML)
	var out, errs bytes.Buffer
	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{nil, exitError, "usage: apps"},
		{[]string{"walk"}, exitError, "unknown command"},
		{[]string{"list", "-corpus", w.corpus}, 0, "shop 1.0.0: smoke, outage, suite; machine ci"},
		{[]string{"list", "-corpus", w.corpus, "-json", "-machine", "ci"}, 0, `["shop"]`},
		{[]string{"list", "-corpus", w.corpus, "-json", "-machine", "big"}, 0, `[]`},
		{[]string{"clean-up"}, exitError, "-context is required"},
		{[]string{"report"}, exitError, "takes directories"},
		{[]string{"run", "-h"}, 0, "-confirm-test-cluster"},
	} {
		out.Reset()
		errs.Reset()
		if code := program(tc.args, nil, &out, &errs); code != tc.code || !strings.Contains(out.String()+errs.String(), tc.want) {
			t.Errorf("%v: exit code %d, output %s%s", tc.args, code, out.String(), errs.String())
		}
	}
}

func TestReadSuite(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := readSuite(dir); err == nil {
		t.Error("no results are no error")
	}
	for name, data := range map[string]string{
		"a.xml": `<testsuite><testcase classname="pkg" name="TestA"/><testcase classname="pkg" name="TestB"><failure message="no"/></testcase></testsuite>`,
		"b.xml": `<testsuites><testsuite><testcase name="[It] works"/><testcase name="[BeforeSuite]"><failure message="down"/></testcase>
			<testcase name="[sig-x] plain"/></testsuite></testsuites>`,
		"c.xml": `<testsuite><testcase classname="pkg" name="TestB"/></testsuite>`, // a retry
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tests, broken, err := readSuite(dir)
	if err != nil || !slices.Equal(broken, []string{"[BeforeSuite] down"}) || len(tests) != 4 || tests["pkg TestB"].Status != results.Failed ||
		tests["works"].Status != results.Passed || tests["[sig-x] plain"].Status != results.Passed {
		t.Errorf("%v, broken %q, %v", tests, broken, err)
	}
}

func TestGap(t *testing.T) {
	at := func(s int64) time.Time { return time.Unix(s, 0) }
	all := answers("10\n11\nx\n12\n19\n30\n")
	if len(all) != 5 {
		t.Fatalf("answers %v", all)
	}
	for _, tc := range []struct{ from, to, want int64 }{{10, 12, 1}, {10, 20, 7}, {12, 40, 11}, {31, 40, 9}, {0, 10, 10}} {
		if got := gap(all, at(tc.from), at(tc.to)); got != time.Duration(tc.want)*time.Second {
			t.Errorf("from %d to %d: %s, not %d s", tc.from, tc.to, got, tc.want)
		}
	}
}

func TestReportsOfARun(t *testing.T) {
	a := &app{Name: "shop", Version: "1", Suite: &suite{}, Smoke: "x", Outage: &outage{}, Exceptions: []results.Exception{{Reason: "why", Decision: "D1", Tests: []string{"c"}}}}
	failed := results.Result{Status: results.Failed, Message: "broken"}
	r := &run{App: "shop", Version: "1", Ways: []string{"smoke", "suite"}, Left: []string{"outage: no link"}, Ended: time.Now(), app: a, dir: t.TempDir(),
		Passes: []*pass{{Nodes: []string{"n"}, Steps: []*step{{Name: "smoke: works", Seconds: 2}},
			Tests: map[string]results.Result{"a": {Status: results.Passed}, "b": failed, "c": failed, "d": {Status: results.NotRun}}}}}
	if got := table([]*run{r}); !strings.Contains(got, "| shop | 1 | passed | not run | FAILED, 3 tests |") {
		t.Errorf("table:\n%s", got)
	}
	if ok, err := writeReport(r, io.Discard); ok || err != nil {
		t.Errorf("good %t, %v", ok, err)
	}
	data, err := os.ReadFile(filepath.Join(r.dir, junitFile))
	if err != nil {
		t.Fatal(err)
	}
	var s junitSuite
	if err = xml.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	if s.Tests != 6 || s.Failures != 1 || s.Skipped != 3 {
		t.Errorf("JUnit:\n%s", data)
	}
	if err = r.save(); err != nil {
		t.Fatal(err)
	}
	w := &world{T: t, corpus: t.TempDir()}
	w.app("shop", appYAML)
	if got, err := loadRun(r.dir, w.corpus); err != nil || len(got.Passes) != 1 || got.app.Name != "shop" {
		t.Errorf("%+v, %v", got, err)
	}
}
