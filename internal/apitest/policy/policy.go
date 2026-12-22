// Package policy runs admission policies of manifests in tests.
package policy

import (
	"fmt"
	"slices"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/cel/environment"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/2youio/2k8s-edge/internal/apitest"
)

// HubUser is 2k8s-hub.
const HubUser = "system:serviceaccount:2k8s-edge:2k8s-hub"

// Load compiles the ValidatingAdmissionPolicy name of policy.yaml as the apiserver does. The function it returns says why the policy
// refuses to let a user create an object, update an old one, or with nil in its place delete that, "" if it does not.
func Load(t *testing.T, name string) func(as string, obj, param runtime.Object, old ...runtime.Object) string {
	t.Helper()
	var p *admissionv1.ValidatingAdmissionPolicy
	bound := false
	for _, o := range apitest.Decode(t, "policy.yaml") {
		if q, ok := o.(*admissionv1.ValidatingAdmissionPolicy); ok && q.Name == name {
			p = q
		}
		if b, ok := o.(*admissionv1.ValidatingAdmissionPolicyBinding); ok && b.Spec.PolicyName == name {
			bound = b.Spec.MatchResources == nil && slices.Equal(b.Spec.ValidationActions, []admissionv1.ValidationAction{admissionv1.Deny}) &&
				(b.Spec.ParamRef == nil || ptr.Deref(b.Spec.ParamRef.ParameterNotFoundAction, "") == admissionv1.DenyAction)
		}
	}
	if p == nil {
		t.Fatalf("no policy %s", name)
	}
	if !bound {
		t.Fatalf("no binding has policy %s refuse everything that it should", name)
	}
	in := labels.Everything()
	if s := p.Spec.MatchConstraints.NamespaceSelector; s != nil {
		var err error
		if in, err = metav1.LabelSelectorAsSelector(s); err != nil {
			t.Fatal(err)
		}
	}
	// The apiserver looks for the parameter before the matchConditions, and refuses without it.
	if p.Spec.ParamKind != nil && in.Empty() {
		t.Fatalf("without its parameter, policy %s refuses everyone's objects in all namespaces", name)
	}
	c, err := cel.NewCompositedCompiler(environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()))
	if err != nil {
		t.Fatal(err)
	}
	opts := cel.OptionalVariableDeclarations{HasParams: p.Spec.ParamKind != nil}
	var vars []cel.NamedExpressionAccessor
	for _, v := range p.Spec.Variables {
		vars = append(vars, &validating.Variable{Name: v.Name, Expression: v.Expression})
	}
	c.CompileAndStoreVariables(vars, opts, environment.NewExpressions)
	var rules, conditions []cel.ExpressionAccessor
	for _, v := range p.Spec.Validations {
		rules = append(rules, &validating.ValidationCondition{Expression: v.Expression, Message: v.Message})
	}
	for i := range p.Spec.MatchConditions {
		conditions = append(conditions, (*matchconditions.MatchCondition)(&p.Spec.MatchConditions[i]))
	}
	compile := func(list []cel.ExpressionAccessor) cel.ConditionEvaluator {
		e := c.CompileCondition(list, opts, environment.NewExpressions)
		if errs := e.CompilationErrors(); len(errs) > 0 {
			t.Fatal(errs)
		}
		return e
	}
	matches, validates := compile(conditions), compile(rules)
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
		kind, err := apiutil.GVKForObject(some, scheme.Scheme)
		if err != nil {
			t.Fatal(err)
		}
		resource, _ := meta.UnsafeGuessKindToResource(kind)
		m := some.(metav1.Object)
		if ns := m.GetNamespace(); ns != "" && !in.Matches(labels.Set{corev1.LabelMetadataName: ns}) {
			return "" // not for this policy
		}
		attr := &admission.VersionedAttributes{VersionedKind: kind, VersionedObject: admission.NewLazyObject(obj), VersionedOldObject: admission.NewLazyObject(before), Attributes: admission.NewAttributesRecord(
			obj, before, kind, m.GetNamespace(), m.GetName(), resource, "", op, options, false, &user.DefaultInfo{Name: as})}
		req := cel.CreateAdmissionRequest(attr.Attributes, metav1.GroupVersionResource(resource), metav1.GroupVersionKind(kind))
		eval := func(e cel.ConditionEvaluator) []cel.EvaluationResult {
			results, _, err := e.ForInput(c.CreateContext(t.Context()), attr, req, cel.OptionalVariableBindings{VersionedParams: param}, nil, celconfig.RuntimeCELCostBudget)
			if err != nil {
				t.Fatal(err)
			}
			return results
		}
		for _, r := range eval(matches) {
			if r.Error != nil {
				return r.Error.Error()
			}
			if r.EvalResult.Value() != true {
				return "" // not for this policy
			}
		}
		for i, r := range eval(validates) {
			if r.Error != nil {
				return fmt.Sprintf("%s: %v", p.Spec.Validations[i].Message, r.Error)
			}
			if r.EvalResult.Value() != true {
				return p.Spec.Validations[i].Message
			}
		}
		return ""
	}
}
