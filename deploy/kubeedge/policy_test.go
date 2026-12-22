package kubeedge

import (
	"fmt"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/cel/environment"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/apitest"
	"github.com/2youio/2k8s-edge/internal/controller/convert"
)

const hubUser = "system:serviceaccount:2k8s-edge:2k8s-hub"

// policy compiles a policy as the apiserver does. The function it returns says why the policy
// refuses to let a user create an object, or update an old one, "" if it does not.
func policy(t *testing.T, name string) func(as string, obj, param runtime.Object, old ...runtime.Object) string {
	t.Helper()
	var p *admissionv1.ValidatingAdmissionPolicy
	for _, o := range apitest.Decode(t, "policy.yaml") {
		if q, ok := o.(*admissionv1.ValidatingAdmissionPolicy); ok && q.Name == name {
			p = q
		}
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
		kind := schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}
		resource := batchv1.SchemeGroupVersion.WithResource("jobs")
		switch obj.(type) {
		case *corev1.Secret:
			kind, resource = corev1.SchemeGroupVersion.WithKind("Secret"), corev1.SchemeGroupVersion.WithResource("secrets")
		case *corev1.ConfigMap:
			kind, resource = corev1.SchemeGroupVersion.WithKind("ConfigMap"), corev1.SchemeGroupVersion.WithResource("configmaps")
		}
		op, before := admission.Create, runtime.Object(nil)
		var options runtime.Object = &metav1.CreateOptions{}
		if len(old) > 0 {
			op, before, options = admission.Update, old[0], &metav1.UpdateOptions{}
			kind, resource = corev1.SchemeGroupVersion.WithKind("Pod"), corev1.SchemeGroupVersion.WithResource("pods")
		}
		m := obj.(metav1.Object)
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

// made returns what 2k8s-hub makes for a node: its Job and the Secret of its bootstrap token.
func made(t *testing.T, mode edgev1.UpgradeMode, settings *corev1.ConfigMap) (*batchv1.Job, *corev1.Secret) {
	t.Helper()
	c := fake.NewClientBuilder().WithObjects(settings).Build()
	s, err := convert.ReadSettings(t.Context(), c, mode)
	if err != nil {
		t.Fatal(err)
	}
	u := &edgev1.EdgeNodeUpgrade{ObjectMeta: metav1.ObjectMeta{Name: "u", UID: "u"}, Spec: edgev1.EdgeNodeUpgradeSpec{Mode: mode}}
	if mode == edgev1.ModeConvert {
		u.Spec.Build, u.Spec.Versions = "2027.01", edgev1.Versions{Kubelet: "v1.34.2+2youio.1", KubeAPI: "0.9.0-rc.1"}
	}
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a", Labels: map[string]string{edgev1.LabelSite: "berlin"}}}
	if err := (&convert.Jobs{Client: c, Reader: c}).Start(t.Context(), s, u, n, time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var jobs batchv1.JobList
	var secrets corev1.SecretList
	if err := c.List(t.Context(), &jobs); err != nil || len(jobs.Items) != 1 {
		t.Fatalf("%d Jobs, %v", len(jobs.Items), err)
	}
	if err := c.List(t.Context(), &secrets); err != nil {
		t.Fatal(err)
	}
	for i := range secrets.Items {
		if sec := &secrets.Items[i]; sec.Namespace == metav1.NamespaceSystem {
			sec.Data = map[string][]byte{} // as the apiserver does before admission
			for k, v := range sec.StringData {
				sec.Data[k] = []byte(v)
			}
			sec.StringData = nil
			return &jobs.Items[0], sec
		}
	}
	return &jobs.Items[0], nil
}

func fullSettings() *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: edgev1.Namespace, Name: convert.SettingsName}, Data: map[string]string{
		"image": "ghcr.io/2youio/2k8s-edge-convert:1@sha256:0", "hub-url": "wss://[2001:db8::1]:443/tunnel", "node-labels": "example.com/a=b,c=d",
		"node-taints": "a=b:NoSchedule", "resolv-conf": "/run/resolv.conf", "https-proxy": "http://user:p%40ss@proxy:3128",
		"no-proxy": "10.0.0.0/8,~x", "releases-url": "https://mirror.example/x", "client-ca.crt": "x"}}
}

func TestJobPolicy(t *testing.T) {
	refusal := policy(t, "2k8s-hub-convert-jobs")
	settings := fullSettings()
	for _, mode := range []edgev1.UpgradeMode{edgev1.ModeConvert, edgev1.ModeRevert} {
		for _, s := range []*corev1.ConfigMap{settings, {ObjectMeta: settings.ObjectMeta, Data: map[string]string{"image": "a", "hub-url": "wss://a"}}} {
			job, _ := made(t, mode, s)
			if got := refusal(hubUser, job, s); got != "" {
				t.Errorf("%s: %s", mode, got)
			}
		}
	}
	good, _ := made(t, edgev1.ModeConvert, settings)
	for name, change := range map[string]func(*corev1.PodSpec, *corev1.Container){
		"another image":      func(_ *corev1.PodSpec, c *corev1.Container) { c.Image = "x" },
		"a command":          func(_ *corev1.PodSpec, c *corev1.Container) { c.Command = []string{"sh"} },
		"other arguments":    func(_ *corev1.PodSpec, c *corev1.Container) { c.Args = []string{"switch", "x"} },
		"no arguments":       func(_ *corev1.PodSpec, c *corev1.Container) { c.Args = nil },
		"a second container": func(p *corev1.PodSpec, c *corev1.Container) { p.Containers = append(p.Containers, *c) },
		"an init container": func(p *corev1.PodSpec, c *corev1.Container) {
			p.InitContainers = []corev1.Container{*c}
		},
		"a hook": func(_ *corev1.PodSpec, c *corev1.Container) {
			c.Lifecycle = &corev1.Lifecycle{PostStart: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"x"}}}}
		},
		"a probe": func(_ *corev1.PodSpec, c *corev1.Container) {
			c.LivenessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"x"}}}}
		},
		"another variable": func(_ *corev1.PodSpec, c *corev1.Container) {
			c.Env = append(c.Env, corev1.EnvVar{Name: "LD_PRELOAD", Value: "/x"})
		},
		"the script's test root": func(_ *corev1.PodSpec, c *corev1.Container) {
			c.Env = append(c.Env, corev1.EnvVar{Name: "CONVERT_TEST_ROOT", Value: "/x"})
		},
		"a value for a shell":  func(_ *corev1.PodSpec, c *corev1.Container) { c.Env[0].Value = "$(id)" },
		"a value of two lines": func(_ *corev1.PodSpec, c *corev1.Container) { c.Env[0].Value = "a\nb" },
		"a value from a Secret": func(_ *corev1.PodSpec, c *corev1.Container) {
			c.Env[0] = corev1.EnvVar{Name: "HUB_URL", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{Key: "x"}}}
		},
		"all of a Secret": func(_ *corev1.PodSpec, c *corev1.Container) {
			c.EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{}}}
		},
		"another directory": func(p *corev1.PodSpec, _ *corev1.Container) { p.Volumes[0].HostPath.Path = "/etc" },
		"another volume": func(p *corev1.PodSpec, _ *corev1.Container) {
			p.Volumes = append(p.Volumes, corev1.Volume{Name: "x", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "2k8s-hub-ca"}}})
		},
		"another Secret": func(p *corev1.PodSpec, _ *corev1.Container) {
			p.Volumes[1].Projected.Sources[0].Secret.Name = "2k8s-hub-ca"
		},
		"more of the Secret": func(p *corev1.PodSpec, _ *corev1.Container) {
			s := p.Volumes[1].Projected.Sources[0].Secret
			s.Items = append(s.Items, corev1.KeyToPath{Key: "sums", Path: "sums"})
		},
		"all of the Secret": func(p *corev1.PodSpec, _ *corev1.Container) { p.Volumes[1].Projected.Sources[0].Secret.Items = nil },
		"another ConfigMap": func(p *corev1.PodSpec, _ *corev1.Container) {
			p.Volumes[1].Projected.Sources[1].ConfigMap.Name = "x"
		},
		"another file": func(p *corev1.PodSpec, _ *corev1.Container) {
			p.Volumes[1].Projected.Sources[4].ConfigMap.Items[0].Path = "sums"
		},
		"over the script": func(_ *corev1.PodSpec, c *corev1.Container) {
			c.VolumeMounts[1].MountPath = "/opt/convert"
		},
		"another account": func(p *corev1.PodSpec, _ *corev1.Container) { p.ServiceAccountName = "2k8s-hub" },
		"a token":         func(p *corev1.PodSpec, _ *corev1.Container) { *p.AutomountServiceAccountToken = true },
	} {
		job := good.DeepCopy()
		pod := &job.Spec.Template.Spec
		change(pod, &pod.Containers[0])
		if refusal(hubUser, job, settings) == "" {
			t.Errorf("%s is allowed", name)
		}
		if got := refusal("admin", job, settings); got != "" {
			t.Errorf("%s: another user is refused: %s", name, got)
		}
	}
}

func TestTokenPolicy(t *testing.T) {
	refusal := policy(t, "2k8s-hub-bootstrap-tokens")
	_, good := made(t, edgev1.ModeConvert, fullSettings())
	if got := refusal(hubUser, good, nil); got != "" {
		t.Error(got)
	}
	for name, change := range map[string]func(*corev1.Secret){
		"another type":  func(s *corev1.Secret) { s.Type = corev1.SecretTypeOpaque },
		"no end":        func(s *corev1.Secret) { delete(s.Data, "expiration") },
		"another group": func(s *corev1.Secret) { s.Data["auth-extra-groups"] = []byte("system:bootstrappers:x") },
		"no group":      func(s *corev1.Secret) { delete(s.Data, "auth-extra-groups") },
		"one group more": func(s *corev1.Secret) {
			s.Data["auth-extra-groups"] = append(s.Data["auth-extra-groups"], ",system:bootstrappers:x"...)
		},
		"for signing": func(s *corev1.Secret) { s.Data["usage-bootstrap-signing"] = []byte("true") },
	} {
		sec := good.DeepCopy()
		change(sec)
		if refusal(hubUser, sec, nil) == "" {
			t.Errorf("%s is allowed", name)
		}
		if sec.Namespace = edgev1.Namespace; refusal(hubUser, sec, nil) != "" {
			t.Errorf("%s: refused in another namespace", name)
		}
	}
}

func TestInputPolicy(t *testing.T) {
	refusal := policy(t, "2k8s-hub-convert-inputs")
	for name, refused := range map[string]bool{convert.SettingsName: true, edgev1.ArtifactsName: true, edgev1.KubeletConfigName: true,
		"kubeedge-nodes": false, "2k8s-hub-ca": false} {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: edgev1.Namespace, Name: name}}
		if got := refusal(hubUser, cm, nil); (got != "") != refused {
			t.Errorf("%s: %q", name, got)
		}
		if got := refusal("admin", cm, nil); got != "" {
			t.Errorf("%s: another user is refused: %s", name, got)
		}
	}
}

func TestPodPolicy(t *testing.T) {
	refusal := policy(t, "2k8s-hub-pod-images")
	old := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Image: "a"}}}}
	tolerant, other, init := old.DeepCopy(), old.DeepCopy(), old.DeepCopy()
	tolerant.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
	other.Spec.Containers[0].Image = "b"
	init.Spec.InitContainers = other.Spec.Containers
	if got := refusal(hubUser, tolerant, nil, old); got != "" {
		t.Error(got)
	}
	for _, p := range []*corev1.Pod{other, init} {
		if refusal(hubUser, p, nil, old) == "" {
			t.Errorf("%+v is allowed", p.Spec)
		}
		if got := refusal("admin", p, nil, old); got != "" {
			t.Errorf("another user is refused: %s", got)
		}
	}
}
