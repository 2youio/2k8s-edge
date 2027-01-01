package main

import (
	_ "embed"
	"slices"

	"k8s.io/apimachinery/pkg/util/version"
	"sigs.k8s.io/yaml"

	"github.com/2youio/2k8s-edge/tests/internal/results"
	"github.com/2youio/2k8s-edge/tests/internal/target"
)

//go:embed exceptions.yaml
var exceptionsYAML []byte

// condition is when an exception holds.
type condition string

const (
	whenAlways      condition = "always"
	whenAutonomy    condition = "autonomy"
	whenUnreachable condition = "core-cannot-reach-pods"
)

// conditions tell whether each holds for a run.
var conditions = map[condition]func(*meta) bool{
	whenAlways: func(*meta) bool { return true },
	// Kubernetes gives pods 300 seconds; the hub changes only a shorter limit than the node's.
	whenAutonomy:    func(m *meta) bool { return m.AutonomySeconds == nil || *m.AutonomySeconds > 300 },
	whenUnreachable: func(m *meta) bool { return m.CoreReachesPods == "no" },
}

// exception lets tests fail on 2k8s-edge nodes while its condition holds.
type exception struct {
	When condition `json:"when"`
	// Its tests are names as in Kubernetes 1.34, or Since; only the SIG of their tags counts.
	results.Exception `json:",inline"`
	// Since and Until are the first and the last Kubernetes version whose tests need it, "" for no bound.
	// A failure in another version is excused all the same: 1.34 has later conformance tests, without the mark.
	Since string `json:"since,omitempty"`
	Until string `json:"until,omitempty"`
}

// expected reports whether the suite of a Kubernetes version should have the tests, and fail them.
func (e *exception) expected(kubernetes string) bool {
	v := version.MustParseGeneric(kubernetes)
	minor := version.MajorMinor(v.Major(), v.Minor())
	return (e.Since == "" || minor.AtLeast(version.MustParseGeneric(e.Since))) &&
		(e.Until == "" || !minor.GreaterThan(version.MustParseGeneric(e.Until)))
}

func loadExceptions() ([]exception, error) {
	var out []exception
	err := yaml.UnmarshalStrict(exceptionsYAML, &out)
	return out, err
}

// excused returns the first exception that lets a test fail in a run, nil if none does.
func excused(all []exception, m *meta, test string) *exception {
	if m.Target != target.Edge {
		return nil
	}
	for i := range all {
		if conditions[all[i].When](m) && slices.ContainsFunc(all[i].Tests, func(t string) bool { return untagged(t) == untagged(test) }) {
			return &all[i]
		}
	}
	return nil
}
