// Package policy runs admission policies of manifests in tests.
package policy

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/matching"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/cel/environment"
	listersv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/2youio/2k8s-edge/internal/apitest"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// HubUser is 2k8s-hub.
const HubUser = "system:serviceaccount:2k8s-edge:2k8s-hub"

// policy is a ValidatingAdmissionPolicy with its binding, compiled as the apiserver does.
type policy struct {
	*admissionv1.ValidatingAdmissionPolicy
	paramRef           *admissionv1.ParamRef
	namespaces         labels.Selector
	compiler           *cel.CompositedCompiler
	matches, validates cel.ConditionEvaluator
}

// load compiles the policies of a file. Each must have a binding that has it refuse all that it should.
func load(t *testing.T, path string) []*policy {
	t.Helper()
	objs := apitest.Decode(t, path)
	var out []*policy
	for _, o := range objs {
		q, ok := o.(*admissionv1.ValidatingAdmissionPolicy)
		if !ok {
			continue
		}
		p := &policy{ValidatingAdmissionPolicy: q, namespaces: labels.Everything()}
		bound := false
		for _, o := range objs {
			if b, ok := o.(*admissionv1.ValidatingAdmissionPolicyBinding); ok && b.Spec.PolicyName == p.Name {
				p.paramRef = b.Spec.ParamRef
				bound = b.Spec.MatchResources == nil && slices.Equal(b.Spec.ValidationActions, []admissionv1.ValidationAction{admissionv1.Deny}) &&
					(b.Spec.ParamRef == nil || ptr.Deref(b.Spec.ParamRef.ParameterNotFoundAction, "") == admissionv1.DenyAction)
			}
		}
		if !bound || (p.paramRef == nil) != (p.Spec.ParamKind == nil) {
			t.Fatalf("no binding has policy %s refuse everything that it should", p.Name)
		}
		if s := p.Spec.MatchConstraints.NamespaceSelector; s != nil {
			var err error
			if p.namespaces, err = metav1.LabelSelectorAsSelector(s); err != nil {
				t.Fatal(err)
			}
		}
		// The apiserver looks for the parameter before the matchConditions, and refuses without it.
		if p.Spec.ParamKind != nil && p.namespaces.Empty() {
			t.Fatalf("without its parameter, policy %s refuses everyone's objects in all namespaces", p.Name)
		}
		p.compile(t)
		out = append(out, p)
	}
	return out
}

func (p *policy) compile(t *testing.T) {
	t.Helper()
	var err error
	if p.compiler, err = cel.NewCompositedCompiler(environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion())); err != nil {
		t.Fatal(err)
	}
	opts := cel.OptionalVariableDeclarations{HasParams: p.Spec.ParamKind != nil}
	var vars []cel.NamedExpressionAccessor
	for _, v := range p.Spec.Variables {
		vars = append(vars, &validating.Variable{Name: v.Name, Expression: v.Expression})
	}
	p.compiler.CompileAndStoreVariables(vars, opts, environment.NewExpressions)
	var rules, conditions []cel.ExpressionAccessor
	for _, v := range p.Spec.Validations {
		rules = append(rules, &validating.ValidationCondition{Expression: v.Expression, Message: v.Message})
	}
	for i := range p.Spec.MatchConditions {
		conditions = append(conditions, (*matchconditions.MatchCondition)(&p.Spec.MatchConditions[i]))
	}
	for _, e := range []struct {
		to   *cel.ConditionEvaluator
		list []cel.ExpressionAccessor
	}{{&p.matches, conditions}, {&p.validates, rules}} {
		*e.to = p.compiler.CompileCondition(e.list, opts, environment.NewExpressions)
		if errs := (*e.to).CompilationErrors(); len(errs) > 0 {
			t.Fatal(errs)
		}
	}
}

// The apiserver's matcher asks for these.
func (p *policy) GetParsedNamespaceSelector() (labels.Selector, error) { return p.namespaces, nil }
func (p *policy) GetParsedObjectSelector() (labels.Selector, error) {
	return metav1.LabelSelectorAsSelector(cmp.Or(p.Spec.MatchConstraints.ObjectSelector, &metav1.LabelSelector{}))
}
func (p *policy) GetMatchResources() admissionv1.MatchResources { return *p.Spec.MatchConstraints }

// namespaces has every namespace, with the label that the apiserver gives each.
type namespaces struct{ listersv1.NamespaceLister }

func (namespaces) Get(name string) (*corev1.Namespace, error) {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelMetadataName: name}}}, nil
}

var (
	scheme     = nodes.Scheme()
	matcher    = matching.NewMatcher(namespaces{}, nil)
	interfaces = admission.NewObjectInterfacesFromScheme(scheme)
)

// refusal says why the policy refuses a request, "" if it does not.
func (p *policy) refusal(ctx context.Context, a admission.Attributes, param func() runtime.Object) (string, error) {
	if ok, _, _, err := matcher.Matches(a, interfaces, p); err != nil || !ok {
		return "", err
	}
	vars := cel.OptionalVariableBindings{}
	if p.Spec.ParamKind != nil {
		if vars.VersionedParams = param(); vars.VersionedParams == nil {
			return "its parameter is not there", nil
		}
	}
	attr := &admission.VersionedAttributes{Attributes: a, VersionedKind: a.GetKind(),
		VersionedObject: admission.NewLazyObject(a.GetObject()), VersionedOldObject: admission.NewLazyObject(a.GetOldObject())}
	req := cel.CreateAdmissionRequest(a, metav1.GroupVersionResource(a.GetResource()), metav1.GroupVersionKind(a.GetKind()))
	conditions, _, err := p.matches.ForInput(p.compiler.CreateContext(ctx), attr, req, vars, nil, celconfig.RuntimeCELCostBudget)
	if err != nil {
		return "", err
	}
	for _, r := range conditions {
		if r.Error != nil {
			return r.Error.Error(), nil
		}
		if r.EvalResult.Value() != true {
			return "", nil
		}
	}
	rules, _, err := p.validates.ForInput(p.compiler.CreateContext(ctx), attr, req, vars, nil, celconfig.RuntimeCELCostBudget)
	if err != nil {
		return "", err
	}
	for i, r := range rules {
		if r.Error != nil {
			return fmt.Sprintf("%s: %v", p.Spec.Validations[i].Message, r.Error), nil
		}
		if r.EvalResult.Value() != true {
			return p.Spec.Validations[i].Message, nil
		}
	}
	return "", nil
}

// Load compiles the ValidatingAdmissionPolicy name of policy.yaml. The function it returns says why the policy
// refuses to let a user create an object, update an old one, or with nil in its place delete that, "" if it does not.
func Load(t *testing.T, name string) func(as string, obj, param runtime.Object, old ...runtime.Object) string {
	t.Helper()
	all := load(t, "policy.yaml")
	i := slices.IndexFunc(all, func(p *policy) bool { return p.Name == name })
	if i < 0 {
		t.Fatalf("no policy %s", name)
	}
	return func(as string, obj, param runtime.Object, old ...runtime.Object) string {
		t.Helper()
		some, op, before := obj, admission.Create, runtime.Object(nil)
		var options runtime.Object = &metav1.CreateOptions{}
		switch {
		case obj == nil:
			some, op, before, options = old[0], admission.Delete, old[0], &metav1.DeleteOptions{}
		case len(old) > 0:
			op, before, options = admission.Update, old[0], &metav1.UpdateOptions{}
		}
		kind, err := apiutil.GVKForObject(some, scheme)
		if err != nil {
			t.Fatal(err)
		}
		resource, _ := meta.UnsafeGuessKindToResource(kind)
		m := some.(metav1.Object)
		got, err := all[i].refusal(t.Context(), admission.NewAttributesRecord(obj, before, kind, namespaceOf(resource, m), m.GetName(), resource, "", op, options, false,
			&user.DefaultInfo{Name: as}), func() runtime.Object { return param })
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
}

// namespaceOf returns the namespace of a request for an object: that for a Namespace is in it itself.
func namespaceOf(res schema.GroupVersionResource, o metav1.Object) string {
	if res.Group == "" && res.Resource == "namespaces" {
		return o.GetName()
	}
	return o.GetNamespace()
}

// All returns an Admit of an apitest.Server with all policies in the folders of deploy.
func All(t *testing.T, deploy string) func(apitest.Write) error {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(deploy, "*", "policy.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no policies in %s: %v", deploy, err)
	}
	var all []*policy
	for _, f := range files {
		all = append(all, load(t, f)...)
	}
	return func(w apitest.Write) error {
		var obj, old runtime.Object
		some, op := w.Object, admission.Create
		if w.Object != nil {
			obj = w.Object
		} else {
			some, op = w.Old, admission.Delete
		}
		if w.Old != nil {
			if old = w.Old; obj != nil {
				op = admission.Update
			}
		}
		a := admission.NewAttributesRecord(obj, old, some.GroupVersionKind(), namespaceOf(w.Resource, some), some.GetName(), w.Resource, w.Subresource, op,
			nil, false, &user.DefaultInfo{Name: w.User, Groups: w.Groups})
		for _, p := range all {
			why, err := p.refusal(context.Background(), a, func() runtime.Object {
				gvk := schema.FromAPIVersionAndKind(p.Spec.ParamKind.APIVersion, p.Spec.ParamKind.Kind)
				res, _ := meta.UnsafeGuessKindToResource(gvk)
				if u := w.Get(res, cmp.Or(p.paramRef.Namespace, a.GetNamespace()), p.paramRef.Name); u != nil {
					return u
				}
				return nil
			})
			if err != nil {
				return err
			}
			if why != "" {
				return fmt.Errorf("ValidatingAdmissionPolicy %s: %s", p.Name, why)
			}
		}
		return nil
	}
}
