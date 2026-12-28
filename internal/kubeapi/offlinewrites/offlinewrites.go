// Package offlinewrites reads which writes 2k8s-kube-api answers while the apiserver is out of reach:
// as done though nobody gets them, or kept to be delivered. deploy/node/offline-writes.yaml is a sample.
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

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/yaml"
)

// Preset is what one component writes.
type Preset struct {
	PodAnnotations  []string `json:"podAnnotations,omitempty"`  // of a pod of this node
	NodeAnnotations []string `json:"nodeAnnotations,omitempty"` // of this node
	// LocalWrites are the resources whose writes the node keeps, to deliver them later.
	LocalWrites []LocalWrite `json:"localWrites,omitempty"`
	// RefreshLists are resources, <plural>.<group>, of which a client's stored lists are read again after each write of its own.
	RefreshLists []string `json:"refreshLists,omitempty"`
}

// Refreshes reports whether RefreshLists has gr.
func (p Preset) Refreshes(gr schema.GroupResource) bool {
	return slices.ContainsFunc(p.RefreshLists, func(r string) bool { return schema.ParseGroupResource(r) == gr })
}

// LocalWrite is a resource whose objects are a node's own.
type LocalWrite struct {
	Resource string   `json:"resource"` // <plural>.<group>
	Verbs    []string `json:"verbs"`
	Owned    Owned    `json:"owned"`
	// IfLost is what to do on the node when an object can no longer be delivered.
	IfLost string `json:"ifLost,omitempty"`
}

// GroupResource is l.Resource.
func (l LocalWrite) GroupResource() schema.GroupResource {
	return schema.ParseGroupResource(l.Resource)
}

// Owned is the rule for the objects that are the node's: either the first two or CreatedHere.
type Owned struct {
	// Field is the path of a field, as spec.node, that has Value, with {node} for the node's name.
	Field string `json:"field,omitempty"`
	Value string `json:"value,omitempty"`
	// CreatedHere is of objects created through the node's 2k8s-kube-api, under names that no other node uses.
	CreatedHere bool `json:"createdHere,omitempty"`
}

const nodeInValue = "{node}"

// By reports whether an object that the node has is node's own.
func (o Owned) By(node string, object map[string]any) bool {
	if o.CreatedHere {
		return true // it has no others
	}
	have, ok, err := unstructured.NestedString(object, strings.Split(o.Field, ".")...)
	return node != "" && ok && err == nil && have == strings.ReplaceAll(o.Value, nodeInValue, node)
}

// Verbs that can be kept.
const (
	VerbCreate = "create"
	VerbUpdate = "update" // and patch
	VerbDelete = "delete"
)

func checkResource(resource string) error {
	gr := schema.ParseGroupResource(resource)
	if len(validation.IsDNS1035Label(gr.Resource)) > 0 || len(validation.IsDNS1123Subdomain(gr.Group)) > 0 {
		return errors.New("is not <plural>.<group>, as widgets.example.com")
	}
	if builtinGroup(gr.Group) {
		return errors.New("is of a built-in API: only custom resources can be here")
	}
	return nil
}

func (l LocalWrite) check() error {
	if err := checkResource(l.Resource); err != nil {
		return err
	}
	if len(l.Verbs) == 0 {
		return errors.New("has no verbs")
	}
	for i, v := range l.Verbs {
		if v != VerbCreate && v != VerbUpdate && v != VerbDelete {
			return fmt.Errorf("has the verb %q, not one of create, update, delete", v)
		}
		if slices.Contains(l.Verbs[:i], v) {
			return fmt.Errorf("has the verb %s twice", v)
		}
	}
	switch o := l.Owned; {
	case o.CreatedHere && (o.Field != "" || o.Value != ""), !o.CreatedHere && o.Field == "":
		return errors.New("needs owned with either field and value, or createdHere")
	case o.CreatedHere:
	case slices.Contains(strings.Split(o.Field, "."), ""):
		return fmt.Errorf("has the field %q, not a path as spec.node", o.Field)
	case !strings.Contains(o.Value, nodeInValue):
		return fmt.Errorf("has the value %q without %s: the objects would be every node's", o.Value, nodeInValue)
	}
	return nil
}

// builtinGroup reports whether the apiserver itself serves a group.
func builtinGroup(group string) bool {
	return !strings.Contains(group, ".") || clientgoscheme.Scheme.IsGroupRegistered(group) ||
		group == "apiextensions.k8s.io" || group == "apiregistration.k8s.io"
}

type config struct {
	// Enabled are the names of the presets that count.
	Enabled []string          `json:"enabled,omitempty"`
	Presets map[string]Preset `json:"presets,omitempty"`
}

// Parse returns the enabled presets of a config as one.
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
		for _, l := range p.LocalWrites {
			if err := l.check(); err != nil {
				return Preset{}, fmt.Errorf("preset %s: localWrites: %q %w", name, l.Resource, err)
			}
		}
		for i, r := range p.RefreshLists {
			err := checkResource(r)
			if err == nil && slices.Contains(p.RefreshLists[:i], r) {
				err = errors.New("is there twice")
			}
			if err != nil {
				return Preset{}, fmt.Errorf("preset %s: refreshLists: %q %w", name, r, err)
			}
		}
	}
	var all Preset
	from := map[string]string{} // the preset of a resource
	for _, name := range c.Enabled {
		p, ok := c.Presets[name]
		if !ok {
			return Preset{}, fmt.Errorf("%q is enabled, but not among the presets", name)
		}
		all.PodAnnotations = append(all.PodAnnotations, p.PodAnnotations...)
		all.NodeAnnotations = append(all.NodeAnnotations, p.NodeAnnotations...)
		all.RefreshLists = append(all.RefreshLists, p.RefreshLists...)
		for _, l := range p.LocalWrites {
			if other, ok := from[l.Resource]; ok {
				return Preset{}, fmt.Errorf("localWrites: %s is in the presets %s and %s, or twice in one", l.Resource, other, name)
			}
			from[l.Resource] = name
			all.LocalWrites = append(all.LocalWrites, l)
		}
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
