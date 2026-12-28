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

func TestLocalWrites(t *testing.T) {
	const (
		field = "{resource: widgets.example.com, verbs: [create, update], owned: {field: spec.node, value: 'on:{node}'}}"
		here  = "{resource: gadgets.example.com, verbs: [create, update, delete], owned: {createdHere: true}, ifLost: restart it}"
	)
	p, err := Parse([]byte("enabled: [a, b]\npresets: {a: {localWrites: [" + field + "]}, b: {podAnnotations: [b], localWrites: [" + here + "]}, c: {localWrites: [" + here + "]}}"))
	if err != nil || len(p.LocalWrites) != 2 || len(p.PodAnnotations) != 1 {
		t.Fatalf("%+v %v", p, err)
	}
	if w := p.LocalWrites[0]; w.Preset != "a" || w.Owned.Of("n1") != "on:n1" || w.GroupResource().Group != "example.com" {
		t.Errorf("%+v", w)
	}
	if w := p.LocalWrites[1]; w.Preset != "b" || !w.Owned.CreatedHere || w.IfLost != "restart it" {
		t.Errorf("%+v", w)
	}
	owned := func(resource, verbs, rule string) string {
		return "presets: {a: {localWrites: [{resource: '" + resource + "', verbs: [" + verbs + "], owned: {" + rule + "}}]}}"
	}
	for name, tc := range map[string]struct{ config, err string }{
		"two presets":      {"enabled: [a, b]\npresets: {a: {localWrites: [" + field + "]}, b: {localWrites: [" + field + "]}}", "widgets.example.com is in the presets a and b"},
		"twice in one":     {"enabled: [a]\npresets: {a: {localWrites: [" + field + ", " + field + "]}}", "or twice in one"},
		"core":             {owned("secrets", "update", "createdHere: true"), "is not <plural>.<group>"},
		"built in":         {owned("leases.coordination.k8s.io", "update", "createdHere: true"), "of a built-in API"},
		"built in, short":  {owned("deployments.apps", "update", "createdHere: true"), "of a built-in API"},
		"definitions":      {owned("customresourcedefinitions.apiextensions.k8s.io", "update", "createdHere: true"), "of a built-in API"},
		"not a resource":   {owned("Widgets/x.example.com", "update", "createdHere: true"), "is not <plural>.<group>"},
		"no verbs":         {owned("widgets.example.com", "", "createdHere: true"), "has no verbs"},
		"another verb":     {owned("widgets.example.com", "patch", "createdHere: true"), `has the verb "patch"`},
		"a verb twice":     {owned("widgets.example.com", "update, update", "createdHere: true"), "verb update twice"},
		"no rule":          {owned("widgets.example.com", "update", ""), "needs owned"},
		"both rules":       {owned("widgets.example.com", "update", "createdHere: true, field: spec.node"), "needs owned"},
		"not a path":       {owned("widgets.example.com", "update", "field: .spec.node, value: '{node}'"), "not a path"},
		"every node's own": {owned("widgets.example.com", "update", "field: spec.node, value: host"), "without {node}"},
		"unknown field":    {owned("widgets.example.com", "update", "label: x"), "unknown field"},
	} {
		if _, err := Parse([]byte(tc.config)); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
