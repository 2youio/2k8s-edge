package offlinewrites

import (
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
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

func TestRefreshLists(t *testing.T) {
	p, err := Parse([]byte("enabled: [a, b]\npresets: {a: {refreshLists: [widgets.example.com]}, b: {refreshLists: [widgets.example.com, gadgets.example.com]}, c: {refreshLists: [things.example.com]}}"))
	is := func(resource string) bool {
		return p.Refreshes(schema.GroupResource{Group: "example.com", Resource: resource})
	}
	if err != nil || !is("widgets") || !is("gadgets") || is("things") || p.Refreshes(schema.GroupResource{Resource: "widgets"}) {
		t.Errorf("%+v %v", p, err)
	}
	for resources, want := range map[string]string{
		"secrets":                    "is not <plural>.<group>",
		"Widgets.example.com":        "is not <plural>.<group>",
		"''":                         "is not <plural>.<group>",
		"leases.coordination.k8s.io": "of a built-in API",
		"widgets.example.com, widgets.example.com": "is there twice",
	} {
		if _, err := Parse([]byte("presets: {a: {refreshLists: [" + resources + "]}}")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", resources, err)
		}
	}
}

func owned(node string) map[string]any { return map[string]any{"spec": map[string]any{"node": node}} }

func TestLocalWrites(t *testing.T) {
	const (
		field = "{resource: widgets.example.com, verbs: [create, update], owned: {field: spec.node, value: 'on:{node}'}}"
		here  = "{resource: gadgets.example.com, verbs: [create, update, delete], owned: {createdHere: true}, ifLost: restart it}"
	)
	p, err := Parse([]byte("enabled: [a, b]\npresets: {a: {localWrites: [" + field + "]}, b: {podAnnotations: [b], localWrites: [" + here + "]}, c: {localWrites: [" + here + "]}}"))
	if err != nil || len(p.LocalWrites) != 2 || len(p.PodAnnotations) != 1 {
		t.Fatalf("%+v %v", p, err)
	}
	if w := p.LocalWrites[0]; !w.Owned.By("n1", owned("on:n1")) || w.Owned.By("n1", owned("on:n2")) || w.Owned.By("", owned("on:")) || w.GroupResource().Group != "example.com" {
		t.Errorf("%+v", w)
	}
	if w := p.LocalWrites[1]; !w.Owned.CreatedHere || w.IfLost != "restart it" {
		t.Errorf("%+v", w)
	}
	with := func(resource, verbs, rule string) string {
		return "presets: {a: {localWrites: [{resource: '" + resource + "', verbs: [" + verbs + "], owned: {" + rule + "}}]}}"
	}
	for name, tc := range map[string]struct{ config, err string }{
		"two presets":      {"enabled: [a, b]\npresets: {a: {localWrites: [" + field + "]}, b: {localWrites: [" + field + "]}}", "widgets.example.com is in the presets a and b"},
		"twice in one":     {"enabled: [a]\npresets: {a: {localWrites: [" + field + ", " + field + "]}}", "or twice in one"},
		"core":             {with("secrets", "update", "createdHere: true"), "is not <plural>.<group>"},
		"built in":         {with("leases.coordination.k8s.io", "update", "createdHere: true"), "of a built-in API"},
		"built in, short":  {with("deployments.apps", "update", "createdHere: true"), "of a built-in API"},
		"definitions":      {with("customresourcedefinitions.apiextensions.k8s.io", "update", "createdHere: true"), "of a built-in API"},
		"not a resource":   {with("Widgets/x.example.com", "update", "createdHere: true"), "is not <plural>.<group>"},
		"no verbs":         {with("widgets.example.com", "", "createdHere: true"), "has no verbs"},
		"another verb":     {with("widgets.example.com", "patch", "createdHere: true"), `has the verb "patch"`},
		"a verb twice":     {with("widgets.example.com", "update, update", "createdHere: true"), "verb update twice"},
		"no rule":          {with("widgets.example.com", "update", ""), "needs owned"},
		"both rules":       {with("widgets.example.com", "update", "createdHere: true, field: spec.node"), "needs owned"},
		"not a path":       {with("widgets.example.com", "update", "field: .spec.node, value: '{node}'"), "not a path"},
		"every node's own": {with("widgets.example.com", "update", "field: spec.node, value: host"), "without {node}"},
		"unknown field":    {with("widgets.example.com", "update", "label: x"), "unknown field"},
	} {
		if _, err := Parse([]byte(tc.config)); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
