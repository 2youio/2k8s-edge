package offlinewrites

import (
	"slices"
	"strings"
	"testing"
)

func TestSample(t *testing.T) {
	p, err := Read("../../../deploy/node/offline-writes.yaml")
	if err != nil || !slices.Contains(p.PodAnnotations, "cni.projectcalico.org/podIP") || !slices.Contains(p.NodeAnnotations, "projectcalico.org/Interfaces") {
		t.Errorf("%+v %v", p, err)
	}
}

func TestParse(t *testing.T) {
	const presets = `
presets:
  a: {podAnnotations: [a.example/x], nodeAnnotations: [a.example/y]}
  b: {podAnnotations: [b]}
`
	for name, tc := range map[string]struct {
		config    string
		pod, node []string
		err       string
	}{
		"nothing":         {"", nil, nil, ""},
		"none enabled":    {presets, nil, nil, ""},
		"one":             {"enabled: [b]" + presets, []string{"b"}, nil, ""},
		"several":         {"enabled: [b, a]" + presets, []string{"b", "a.example/x"}, []string{"a.example/y"}, ""},
		"upper case":      {"enabled: [a]\npresets: {a: {podAnnotations: [A.example/X]}}", []string{"A.example/X"}, nil, ""},
		"unknown preset":  {"enabled: [a, c]" + presets, nil, nil, `"c" is enabled, but not among the presets`},
		"unknown field":   {"presets: {a: {annotations: [x]}}", nil, nil, "unknown field"},
		"twice":           {"presets: {a: {}, a: {}}", nil, nil, "already set"},
		"not a name":      {"presets: {a: {nodeAnnotations: ['a.example/*']}}", nil, nil, "preset a: \"a.example/*\" is not the name"},
		"only the preset": {"calico", nil, nil, "cannot unmarshal"},
	} {
		p, err := Parse([]byte(tc.config))
		if !slices.Equal(p.PodAnnotations, tc.pod) || !slices.Equal(p.NodeAnnotations, tc.node) ||
			(err == nil) != (tc.err == "") || (err != nil && !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: %+v %v", name, p, err)
		}
	}
	if p, err := Read("/none"); err != nil || p.PodAnnotations != nil {
		t.Errorf("no file: %+v %v", p, err)
	}
}
