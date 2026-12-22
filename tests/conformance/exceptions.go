package main

import (
	_ "embed"
	"slices"

	"sigs.k8s.io/yaml"
)

//go:embed exceptions.yaml
var exceptionsYAML []byte

// condition is when an exception holds.
type condition string

const (
	whenSiteLocal   condition = "site-local"
	whenUnreachable condition = "core-cannot-reach-pods"
)

// conditions tell whether each holds for a run.
var conditions = map[condition]func(*meta) bool{
	whenSiteLocal:   func(m *meta) bool { return m.SiteLocal },
	whenUnreachable: func(m *meta) bool { return m.CoreReachesPods == "no" },
}

// exception lets tests fail on 2k8s-edge nodes while its condition holds.
type exception struct {
	When     condition `json:"when"`
	Reason   string    `json:"reason"`
	Decision string    `json:"decision"`
	// Tests are names as in Kubernetes 1.34; only the SIG of their tags counts.
	Tests []string `json:"tests"`
}

func loadExceptions() ([]exception, error) {
	var out []exception
	err := yaml.UnmarshalStrict(exceptionsYAML, &out)
	return out, err
}

// excused returns the first exception that lets a test fail in a run, nil if none does.
func excused(all []exception, m *meta, test string) *exception {
	if m.Target != kind2k8sEdge {
		return nil
	}
	for i := range all {
		if conditions[all[i].When](m) && slices.ContainsFunc(all[i].Tests, func(t string) bool { return untagged(t) == untagged(test) }) {
			return &all[i]
		}
	}
	return nil
}
