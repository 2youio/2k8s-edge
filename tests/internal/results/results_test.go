package results

import (
	"maps"
	"slices"
	"testing"
)

func TestJUnit(t *testing.T) {
	tests, broken, err := Tests([]byte(junit))
	want := map[string]Result{"a [Conformance]": {Failed, "no <answer>"}, "b": {NotRun, "skipped - no time"}, "c": {Failed, "timedout"}, "d": {Passed, ""}}
	if err != nil || !maps.Equal(tests, want) || !slices.Equal(broken, []string{"[ReportAfterSuite] x failed"}) {
		t.Errorf("%v, %v, %v", tests, broken, err)
	}
	for _, bad := range []string{"", "<testsuites></testsuites>", junit[:200]} {
		if _, _, err := Tests([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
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
