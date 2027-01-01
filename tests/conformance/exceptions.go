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
	whenAutonomy    condition = "autonomy"
	whenUnreachable condition = "core-cannot-reach-pods"
)

// conditions tell whether each holds for a run.
var conditions = map[condition]func(*meta) bool{
	// Kubernetes gives pods 300 seconds; the hub changes only a shorter limit than the node's.
	whenAutonomy:    func(m *meta) bool { return m.AutonomySeconds == nil || *m.AutonomySeconds > 300 },
	whenUnreachable: func(m *meta) bool { return m.CoreReachesPods == "no" },
}

// exception lets tests fail on 2k8s-edge nodes while its condition holds.
type exception struct {
	When condition `json:"when"`
	// Its tests are names as in Kubernetes 1.34, or Since; only the SIG of their tags counts.
	results.Exception `json:",inline"`
	// Since is the first Kubernetes version whose suite has the tests, "" for all that are tested.
	Since string `json:"since,omitempty"`
}

// expected reports whether the suite of a Kubernetes version should have the tests.
func (e *exception) expected(kubernetes string) bool {
	return e.Since == "" || version.MustParseGeneric(kubernetes).AtLeast(version.MustParseGeneric(e.Since))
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
