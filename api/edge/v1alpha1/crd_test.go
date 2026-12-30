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
	"k8s.io/apimachinery/pkg/util/json"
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
	b, err := yaml.YAMLToJSON([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]interface{}
	if err := json.Unmarshal(b, &m); err != nil { // with integers, as the apiserver has them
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
	if err != nil || len(files) != 1 {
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

// A status that says which range the site has, below the spec.
const chosen = "status: {nodes: 0, readyNodes: 0, connectedTunnels: 0, podCIDR: 10.64.32.0/20, nodeCIDRMaskSize: 26}\n"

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
		{"range size", site("berlin", "  podCIDRMaskSize: 18\n"), "", ""},
		{"range size out of range", site("berlin", "  podCIDRMaskSize: 31\n"), "", "podCIDRMaskSize"},
		{"another range than the chosen one", site("berlin", "  podCIDR: 10.70.0.0/20\n") + chosen, site("berlin", "  {}\n") + chosen, "has the range 10.64.32.0/20"},
		{"the chosen range written down", site("berlin", "  podCIDR: 10.64.32.0/20\n") + chosen, site("berlin", "  {}\n") + chosen, ""},
		{"another block size than that of the pool", site("berlin", "  nodeCIDRMaskSize: 25\n") + chosen, site("berlin", "  {}\n") + chosen, "has blocks of status.nodeCIDRMaskSize"},
		{"the block size written down", site("berlin", "  nodeCIDRMaskSize: 26\n") + chosen, site("berlin", "  {}\n") + chosen, ""},
		{"other settings of a site with a range", site("berlin", "  autonomySeconds: 5\n") + chosen, site("berlin", "  {}\n") + chosen, ""},
		// The status may differ from the spec, as when a pool was made again by hand: the rest can still be changed.
		{"other settings of a site that differs", site("berlin", "  autonomySeconds: 5\n  podCIDR: 10.70.0.0/20\n") + chosen,
			site("berlin", "  podCIDR: 10.70.0.0/20\n") + chosen, ""},
	} {
		t.Run(tc.name, func(t *testing.T) { expect(t, v.validate(t, tc.obj, tc.old), tc.want) })
	}
}
