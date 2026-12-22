package v1alpha1_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/listtype"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/yaml"
)

var crdDir = filepath.Join("..", "..", "..", "deploy", "crds")

// crdValidator checks objects as the apiserver would: OpenAPI schema, list types, CEL rules.
type crdValidator struct {
	schema validation.SchemaValidator
	cel    *cel.Validator
	s      *structuralschema.Structural
}

func readCRD(t *testing.T, file string) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(crdDir, file))
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.UnmarshalStrict(data, &crd); err != nil {
		t.Fatal(err)
	}
	return &crd
}

func loadCRD(t *testing.T, file string) *crdValidator {
	t.Helper()
	crd := readCRD(t, file)
	if crd.Spec.Scope != apiextensionsv1.ClusterScoped {
		t.Fatalf("%s: scope %s, want Cluster", file, crd.Spec.Scope)
	}
	var internal apiextensions.JSONSchemaProps
	if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &internal, nil); err != nil {
		t.Fatal(err)
	}
	sv, _, err := validation.NewSchemaValidator(&internal)
	if err != nil {
		t.Fatal(err)
	}
	s, err := structuralschema.NewStructural(&internal)
	if err != nil {
		t.Fatal(err)
	}
	cv := cel.NewValidator(s, true, 1_000_000)
	if cv == nil {
		t.Fatalf("%s: no CEL rules", file)
	}
	return &crdValidator{schema: sv, cel: cv, s: s}
}

func (v *crdValidator) validate(t *testing.T, objYAML, oldYAML string) field.ErrorList {
	t.Helper()
	obj := parse(t, objYAML)
	var old map[string]interface{}
	var errs field.ErrorList
	if oldYAML == "" {
		errs = validation.ValidateCustomResource(nil, obj, v.schema)
	} else {
		old = parse(t, oldYAML)
		errs = validation.ValidateCustomResourceUpdate(nil, obj, old, v.schema)
	}
	errs = append(errs, listtype.ValidateListSetsAndMaps(nil, v.s, obj)...)
	celErrs, _ := v.cel.Validate(context.Background(), nil, v.s, obj, old, 10_000_000)
	return append(errs, celErrs...)
}

func parse(t *testing.T, s string) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := yaml.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func expect(t *testing.T, errs field.ErrorList, want string) {
	t.Helper()
	if want == "" {
		if len(errs) > 0 {
			t.Errorf("unexpected errors: %v", errs.ToAggregate())
		}
		return
	}
	if len(errs) == 0 || !strings.Contains(errs.ToAggregate().Error(), want) {
		t.Errorf("errors %v, want one with %q", errs.ToAggregate(), want)
	}
}

// TestCRDsAreAccepted runs the apiserver's checks of a new CRD, such as the CEL cost limits.
func TestCRDsAreAccepted(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(crdDir, "edge.2you.io_*.yaml"))
	if err != nil || len(files) != 2 {
		t.Fatalf("CRDs %v, %v", files, err)
	}
	for _, file := range files {
		crd := readCRD(t, filepath.Base(file))
		apiextensionsv1.SetObjectDefaults_CustomResourceDefinition(crd)
		crd.Status.StoredVersions = []string{crd.Spec.Versions[0].Name}
		var internal apiextensions.CustomResourceDefinition
		if err := apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(crd, &internal, nil); err != nil {
			t.Fatal(err)
		}
		if errs := crdvalidation.ValidateCustomResourceDefinition(t.Context(), &internal); len(errs) != 0 {
			t.Errorf("%s: %v", filepath.Base(file), errs.ToAggregate())
		}
	}
}

func site(name, spec string) string {
	return "apiVersion: edge.2you.io/v1alpha1\nkind: Site\nmetadata:\n  name: " + name + "\nspec:\n" + spec
}

func TestSiteSchema(t *testing.T) {
	v := loadCRD(t, "edge.2you.io_sites.yaml")
	long := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, obj, old, want string
	}{
		{"valid", site("berlin", "  autonomySeconds: 172800\n  siteLocal: true\n  podCIDR: 10.65.0.0/20\n"), "", ""},
		{"empty spec", site("berlin", "  {}\n"), "", ""},
		{"host bits", site("berlin", "  podCIDR: 10.65.0.1/20\n"), "", "no host bits"},
		{"ipv6", site("berlin", "  podCIDR: fd00::/64\n"), "", "IPv4"},
		{"not a cidr", site("berlin", "  podCIDR: berlin\n"), "", "IPv4 CIDR"},
		{"mask shorter than range", site("berlin", "  podCIDR: 10.65.0.0/20\n  nodeCIDRMaskSize: 16\n"), "", "nodeCIDRMaskSize must not be shorter"},
		{"default mask longer than range", site("berlin", "  podCIDR: 10.65.0.0/27\n"), "", "nodeCIDRMaskSize must not be shorter"},
		{"negative autonomy", site("berlin", "  autonomySeconds: -1\n"), "", "autonomySeconds"},
		{"mask out of range", site("berlin", "  nodeCIDRMaskSize: 31\n"), "", "nodeCIDRMaskSize"},
		{"name too long", site(long, "  {}\n"), "", "at most 63"},
		{"set podCIDR later", site("berlin", "  podCIDR: 10.65.0.0/20\n"), site("berlin", "  autonomySeconds: 1\n"), ""},
		{"change podCIDR", site("berlin", "  podCIDR: 10.66.0.0/20\n"), site("berlin", "  podCIDR: 10.65.0.0/20\n"), "cannot be changed"},
		{"remove podCIDR", site("berlin", "  autonomySeconds: 1\n"), site("berlin", "  podCIDR: 10.65.0.0/20\n"), "cannot be changed"},
		{"change mask", site("berlin", "  podCIDR: 10.65.0.0/20\n  nodeCIDRMaskSize: 24\n"), site("berlin", "  podCIDR: 10.65.0.0/20\n"), "nodeCIDRMaskSize cannot be changed"},
		{"change autonomy", site("berlin", "  podCIDR: 10.65.0.0/20\n  autonomySeconds: 5\n"), site("berlin", "  podCIDR: 10.65.0.0/20\n"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) { expect(t, v.validate(t, tc.obj, tc.old), tc.want) })
	}
}

func upgrade(spec string) string {
	return "apiVersion: edge.2you.io/v1alpha1\nkind: EdgeNodeUpgrade\nmetadata:\n  name: build-2027-01\nspec:\n" + spec
}

const baseSpec = "  build: \"2027.01\"\n  versions:\n    kubelet: v1.34.2\n    kubeApi: 0.9.0\n"

func TestEdgeNodeUpgradeSchema(t *testing.T) {
	v := loadCRD(t, "edge.2you.io_edgenodeupgrades.yaml")
	groups := "  groups:\n  - selector: topology.2you.io/site=plant-a\n  - selector: upgrade-wave=2\n    concurrency: 5\n"
	for _, tc := range []struct {
		name, obj, old, want string
	}{
		{"valid", upgrade(baseSpec + groups + "  nodes: [edge-0001, edge-0002]\n  drainTimeout: 10m\n  nodeTimeout: 30m\n"), "", ""},
		{"compound timeouts", upgrade(baseSpec + "  drainTimeout: 1h30m0s\n  nodeTimeout: 1.5h\n"), "", ""},
		{"timeout with words", upgrade(baseSpec + "  drainTimeout: 10 minutes\n"), "", "drainTimeout"},
		{"timeout without a unit", upgrade(baseSpec + "  nodeTimeout: \"30\"\n"), "", "nodeTimeout"},
		{"timeout too long for a duration", upgrade(baseSpec + "  nodeTimeout: 9999999999h\n"), "", "nodeTimeout"},
		{"no versions", upgrade("  build: \"2027.01\"\n"), "", "build and versions are required"},
		{"empty kubelet", upgrade("  build: b\n  versions:\n    kubelet: \"\"\n    kubeApi: 0.9.0\n"), "", "kubelet"},
		{"version with slash", upgrade("  build: b\n  versions:\n    kubelet: ../x\n    kubeApi: 0.9.0\n"), "", "kubelet"},
		{"build not a label value", upgrade("  build: \"a b\"\n  versions:\n    kubelet: v1\n    kubeApi: v1\n"), "", "build"},
		{"zero concurrency", upgrade(baseSpec + "  groups:\n  - selector: a=b\n    concurrency: 0\n"), "", "concurrency"},
		{"empty selector", upgrade(baseSpec + "  groups:\n  - selector: \"\"\n"), "", "selector"},
		{"duplicate node", upgrade(baseSpec + "  nodes: [a, a]\n"), "", "Duplicate"},
		{"stop", upgrade(baseSpec + "  stop: true\n"), upgrade(baseSpec), ""},
		{"unstop", upgrade(baseSpec + "  stop: false\n"), upgrade(baseSpec + "  stop: true\n"), "stop cannot be undone"},
		{"unstop by removal", upgrade(baseSpec), upgrade(baseSpec + "  stop: true\n"), "stop cannot be undone"},
		{"change versions", upgrade("  build: \"2027.01\"\n  versions:\n    kubelet: v1.34.3\n    kubeApi: 0.9.0\n"), upgrade(baseSpec), "versions are immutable"},
		{"change build", upgrade("  build: \"2027.02\"\n  versions:\n    kubelet: v1.34.2\n    kubeApi: 0.9.0\n"), upgrade(baseSpec), "build is immutable"},
		{"add groups", upgrade(baseSpec + groups), upgrade(baseSpec), "groups and nodes cannot be changed"},
		{"change groups", upgrade(baseSpec + "  groups:\n  - selector: a=c\n"), upgrade(baseSpec + "  groups:\n  - selector: a=b\n"), "groups are immutable"},
		{"change nodes", upgrade(baseSpec + "  nodes: [b]\n"), upgrade(baseSpec + "  nodes: [a]\n"), "nodes are immutable"},
		{"convert a node", upgrade(baseSpec + "  mode: Convert\n  nodes: [a]\n  concurrency: 3\n"), "", ""},
		{"convert a group", upgrade(baseSpec + "  mode: Convert\n" + groups), "", ""},
		{"convert everything", upgrade(baseSpec + "  mode: Convert\n"), "", "need nodes or groups"},
		{"convert no nodes", upgrade(baseSpec + "  mode: Convert\n  nodes: []\n"), "", "need nodes or groups"},
		{"convert to no version", upgrade("  mode: Convert\n  nodes: [a]\n"), "", "build and versions are required"},
		{"revert", upgrade("  mode: Revert\n  nodes: [a]\n"), "", ""},
		{"revert to a version", upgrade(baseSpec + "  mode: Revert\n  nodes: [a]\n"), "", "not allowed with mode Revert"},
		{"revert everything", upgrade("  mode: Revert\n"), "", "need nodes or groups"},
		{"mode Upgrade", upgrade(baseSpec + "  mode: Upgrade\n"), "", ""},
		{"unknown mode", upgrade(baseSpec + "  mode: Remove\n"), "", "mode"},
		{"change mode", upgrade(baseSpec + "  mode: Convert\n  nodes: [a]\n"), upgrade(baseSpec + "  mode: Upgrade\n  nodes: [a]\n"), "mode is immutable"},
		{"add mode", upgrade(baseSpec + "  mode: Convert\n  nodes: [a]\n"), upgrade(baseSpec + "  nodes: [a]\n"), "mode, build, versions and concurrency cannot be changed"},
		{"evictApplications", upgrade(baseSpec + "  evictApplications: true\n  settleTime: 2m\n"), "", ""},
		{"add evictApplications", upgrade(baseSpec + "  evictApplications: true\n"), upgrade(baseSpec), "evictApplications cannot be changed"},
		{"change settleTime", upgrade(baseSpec + "  settleTime: 0s\n"), upgrade(baseSpec), ""},
		{"settleTime with words", upgrade(baseSpec + "  settleTime: a while\n"), "", "settleTime"},
		{"zero concurrency of the last group", upgrade(baseSpec + "  concurrency: 0\n"), "", "concurrency"},
		{"change concurrency", upgrade(baseSpec + "  concurrency: 2\n"), upgrade(baseSpec + "  concurrency: 1\n"), "concurrency is immutable"},
		{"stop a conversion", upgrade(baseSpec + "  mode: Convert\n  nodes: [a]\n  stop: true\n"), upgrade(baseSpec + "  mode: Convert\n  nodes: [a]\n"), ""},
		{"host step", upgrade(baseSpec + "  hostStep: {revision: 3f9c1a7e}\n  evictApplications: true\n"), "", ""},
		{"host step without a drain", upgrade(baseSpec + "  mode: Upgrade\n  hostStep: {revision: a, withoutDrain: true}\n"), "", ""},
		{"host step of no revision", upgrade(baseSpec + "  hostStep: {}\n"), "", "revision"},
		{"host step's revision not a label value", upgrade(baseSpec + "  hostStep: {revision: a b}\n"), "", "revision"},
		{"host step in a conversion", upgrade(baseSpec + "  mode: Convert\n  nodes: [a]\n  hostStep: {revision: a}\n"), "", "mode Upgrade only"},
		{"host step with and without a drain", upgrade(baseSpec + "  hostStep: {revision: a, withoutDrain: true}\n  evictApplications: true\n"), "", "exclude each other"},
		{"add a host step", upgrade(baseSpec + "  hostStep: {revision: a}\n"), upgrade(baseSpec), "cannot be added"},
		{"remove a host step", upgrade(baseSpec), upgrade(baseSpec + "  hostStep: {revision: a}\n"), "cannot be added or removed"},
		{"change a host step", upgrade(baseSpec + "  hostStep: {revision: b}\n"), upgrade(baseSpec + "  hostStep: {revision: a}\n"), "hostStep is immutable"},
		{"change withoutDrain", upgrade(baseSpec + "  hostStep: {revision: a}\n"), upgrade(baseSpec + "  hostStep: {revision: a, withoutDrain: true}\n"), "hostStep is immutable"},
		{"leave out withoutDrain: false", upgrade(baseSpec + "  hostStep: {revision: a}\n"), upgrade(baseSpec + "  hostStep: {revision: a, withoutDrain: false}\n"), ""},
		{"stop with a host step", upgrade(baseSpec + "  hostStep: {revision: a}\n  stop: true\n"), upgrade(baseSpec + "  hostStep: {revision: a}\n"), ""},
		{"change drain timeout", upgrade(baseSpec + "  drainTimeout: 20m\n"), upgrade(baseSpec), ""},
	} {
		t.Run(tc.name, func(t *testing.T) { expect(t, v.validate(t, tc.obj, tc.old), tc.want) })
	}
}
