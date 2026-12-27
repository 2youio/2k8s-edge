// Package offlinewrites reads which writes 2k8s-kube-api answers as done while the apiserver is out
// of reach, though nobody gets them. deploy/node/offline-writes.yaml is a sample.
package offlinewrites

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

// Preset are the annotations that one component writes.
type Preset struct {
	PodAnnotations  []string `json:"podAnnotations,omitempty"`  // of a pod of this node
	NodeAnnotations []string `json:"nodeAnnotations,omitempty"` // of this node
}

type config struct {
	// Enabled are the names of the presets that count.
	Enabled []string          `json:"enabled,omitempty"`
	Presets map[string]Preset `json:"presets,omitempty"`
}

// Parse returns all annotations of the enabled presets in a config.
func Parse(b []byte) (Preset, error) {
	var c config
	if err := yaml.UnmarshalStrict(b, &c); err != nil {
		return Preset{}, err
	}
	for _, name := range slices.Sorted(maps.Keys(c.Presets)) {
		p := c.Presets[name]
		for _, a := range slices.Concat(p.PodAnnotations, p.NodeAnnotations) {
			if why := validation.IsQualifiedName(strings.ToLower(a)); why != nil {
				return Preset{}, fmt.Errorf("preset %s: %q is not the name of an annotation: %s", name, a, strings.Join(why, "; "))
			}
		}
	}
	var all Preset
	for _, name := range c.Enabled {
		p, ok := c.Presets[name]
		if !ok {
			return Preset{}, fmt.Errorf("%q is enabled, but not among the presets", name)
		}
		all.PodAnnotations = append(all.PodAnnotations, p.PodAnnotations...)
		all.NodeAnnotations = append(all.NodeAnnotations, p.NodeAnnotations...)
	}
	return all, nil
}

// File is the config in the agent's directory dir.
func File(dir string) string { return filepath.Join(dir, "etc", "offline-writes.yaml") }

// Read parses a file; one that is not there enables nothing.
func Read(path string) (Preset, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Preset{}, nil
	}
	if err != nil {
		return Preset{}, err
	}
	return Parse(b)
}
