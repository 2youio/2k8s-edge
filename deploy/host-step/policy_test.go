package hoststep

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/apitest"
	"github.com/2youio/2k8s-edge/internal/apitest/policy"
	"github.com/2youio/2k8s-edge/internal/controller/hoststep"
)

func example(t *testing.T) *corev1.PodTemplate {
	t.Helper()
	for _, o := range apitest.Decode(t, "example.yaml") {
		if p, ok := o.(*corev1.PodTemplate); ok {
			if p.Namespace != hoststep.Namespace || p.Name != hoststep.Name {
				t.Fatalf("PodTemplate %s/%s", p.Namespace, p.Name)
			}
			return p
		}
	}
	t.Fatal("no PodTemplate")
	return nil
}

func jobOf(tmpl *corev1.PodTemplate) *batchv1.Job {
	u := &edgev1.EdgeNodeUpgrade{ObjectMeta: metav1.ObjectMeta{Name: "u", UID: "u"}, Spec: edgev1.EdgeNodeUpgradeSpec{Build: "2027.01",
		Versions: edgev1.Versions{Kubelet: "v1.34.2+2youio.1", KubeAPI: "0.9.0-rc.1"}, HostStep: &edgev1.HostStep{Revision: hoststep.Revision(tmpl)}}}
	now := time.Now()
	return hoststep.Job(tmpl, u, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "n"}}, now, now.Add(time.Hour))
}

func TestPolicy(t *testing.T) {
	refusal := policy.Load(t, "2k8s-hub-host-steps")
	tmpl := example(t)
	if err := hoststep.Check(tmpl); err != nil {
		t.Fatal(err)
	}
	good := jobOf(tmpl)
	if got := refusal(policy.HubUser, good, tmpl); got != "" {
		t.Fatal(got)
	}
	for name, change := range map[string]func(*batchv1.Job, *corev1.PodSpec){
		"another image":     func(_ *batchv1.Job, p *corev1.PodSpec) { p.Containers[0].Image = "x" },
		"another command":   func(_ *batchv1.Job, p *corev1.PodSpec) { p.Containers[0].Command[1] = "/x" },
		"another ConfigMap": func(_ *batchv1.Job, p *corev1.PodSpec) { p.Volumes[0].ConfigMap.Name = "x" },
		"one more variable": func(_ *batchv1.Job, p *corev1.PodSpec) {
			p.Containers[0].Env = append(p.Containers[0].Env, corev1.EnvVar{Name: "LD_PRELOAD", Value: "/x"})
		},
		"one more container":   func(_ *batchv1.Job, p *corev1.PodSpec) { p.Containers = append(p.Containers, p.Containers[0]) },
		"fewer privileges":     func(_ *batchv1.Job, p *corev1.PodSpec) { p.Containers[0].SecurityContext = nil },
		"no node":              func(_ *batchv1.Job, p *corev1.PodSpec) { p.NodeName = "" },
		"no time limit":        func(_ *batchv1.Job, p *corev1.PodSpec) { p.ActiveDeadlineSeconds = nil },
		"other tolerations":    func(_ *batchv1.Job, p *corev1.PodSpec) { p.Tolerations[0].Key = "x" },
		"another priority":     func(_ *batchv1.Job, p *corev1.PodSpec) { p.PriorityClassName = "x" },
		"retries":              func(j *batchv1.Job, _ *corev1.PodSpec) { j.Spec.BackoffLimit = ptr.To[int32](6) },
		"many pods":            func(j *batchv1.Job, _ *corev1.PodSpec) { j.Spec.Parallelism = ptr.To[int32](2) },
		"many runs":            func(j *batchv1.Job, _ *corev1.PodSpec) { j.Spec.Completions = ptr.To[int32](2) },
		"another revision":     func(j *batchv1.Job, _ *corev1.PodSpec) { j.Spec.Template.Annotations["edge.2you.io/host-step"] = "2" },
		"no limit for the Job": func(j *batchv1.Job, _ *corev1.PodSpec) { j.Spec.ActiveDeadlineSeconds = nil },
		"no end":               func(j *batchv1.Job, _ *corev1.PodSpec) { j.Spec.TTLSecondsAfterFinished = nil },
		"an index":             func(j *batchv1.Job, _ *corev1.PodSpec) { j.Spec.CompletionMode = ptr.To(batchv1.IndexedCompletion) },
		"failures that do not count": func(j *batchv1.Job, _ *corev1.PodSpec) {
			j.Spec.PodFailurePolicy = &batchv1.PodFailurePolicy{Rules: []batchv1.PodFailurePolicyRule{{Action: batchv1.PodFailurePolicyActionIgnore}}}
		},
		"a Job for later":        func(j *batchv1.Job, _ *corev1.PodSpec) { j.Spec.Suspend = ptr.To(true) },
		"another controller":     func(j *batchv1.Job, _ *corev1.PodSpec) { j.Spec.ManagedBy = ptr.To("example.com/x") },
		"its own selector":       func(j *batchv1.Job, _ *corev1.PodSpec) { j.Spec.ManualSelector = ptr.To(true) },
		"a finalizer":            func(j *batchv1.Job, _ *corev1.PodSpec) { j.Finalizers = []string{"example.com/x"} },
		"a finalizer of the pod": func(j *batchv1.Job, _ *corev1.PodSpec) { j.Spec.Template.Finalizers = []string{"example.com/x"} },
		"another label":          func(j *batchv1.Job, _ *corev1.PodSpec) { j.Spec.Template.Labels["x"] = "y" },
		"no deadline to read":    func(j *batchv1.Job, _ *corev1.PodSpec) { delete(j.Spec.Template.Annotations, "edge.2you.io/deadline") },
		"no annotations":         func(j *batchv1.Job, _ *corev1.PodSpec) { j.Spec.Template.Annotations = nil },
		"another annotation":     func(j *batchv1.Job, _ *corev1.PodSpec) { j.Spec.Template.Annotations["x"] = "y" },
		"a value for a shell": func(j *batchv1.Job, _ *corev1.PodSpec) {
			j.Spec.Template.Annotations["edge.2you.io/build"] = "$(id)"
		},
		"a value of two lines": func(j *batchv1.Job, _ *corev1.PodSpec) { j.Spec.Template.Annotations["edge.2you.io/build"] = "a\nb" },
	} {
		job := good.DeepCopy()
		change(job, &job.Spec.Template.Spec)
		if refusal(policy.HubUser, job, tmpl) == "" {
			t.Errorf("%s is allowed", name)
		}
		if got := refusal("admin", job, tmpl); got != "" {
			t.Errorf("%s: another user is refused: %s", name, got)
		}
	}
}

// TestPolicyAfterDefaults: the apiserver fills in fields before the policy sees the Job.
func TestPolicyAfterDefaults(t *testing.T) {
	refusal := policy.Load(t, "2k8s-hub-host-steps")
	tmpl := example(t)
	job := jobOf(tmpl)
	job.Spec.CompletionMode, job.Spec.Suspend, job.Spec.ManualSelector = ptr.To(batchv1.NonIndexedCompletion), ptr.To(false), ptr.To(false)
	job.Spec.PodReplacementPolicy, job.Spec.Selector = ptr.To(batchv1.TerminatingOrFailed), &metav1.LabelSelector{}
	for _, l := range []string{"controller-uid", "job-name", "batch.kubernetes.io/controller-uid", "batch.kubernetes.io/job-name"} {
		job.Spec.Template.Labels[l] = "x"
	}
	if got := refusal(policy.HubUser, job, tmpl); got != "" {
		t.Error(got)
	}
}

// TestInputPolicy: 2k8s-hub cannot change what a step reads.
func TestInputPolicy(t *testing.T) {
	refusal := policy.Load(t, "2k8s-hub-host-step-inputs")
	in := metav1.ObjectMeta{Namespace: hoststep.Namespace, Name: "x"}
	if refusal(policy.HubUser, &corev1.ConfigMap{ObjectMeta: in}, nil) == "" {
		t.Error("the hub may create a ConfigMap")
	}
	if refusal(policy.HubUser, &corev1.Pod{ObjectMeta: in}, nil, &corev1.Pod{ObjectMeta: in}) == "" {
		t.Error("the hub may change a pod")
	}
	for _, o := range []client.Object{&corev1.Node{}, &corev1.Namespace{}, &edgev1.Site{}, &edgev1.EdgeNodeUpgrade{}, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default"}}} {
		o.SetName("2k8s-edge-host")
		if got := refusal(policy.HubUser, o, nil, o) + refusal(policy.HubUser, o, nil); got != "" {
			t.Errorf("%T: %s", o, got)
		}
	}
	if got := refusal("admin", &corev1.ConfigMap{ObjectMeta: in}, nil); got != "" {
		t.Error("another user is refused: " + got)
	}
	in.Namespace = edgev1.Namespace
	if got := refusal(policy.HubUser, &corev1.ConfigMap{ObjectMeta: in}, nil); got != "" {
		t.Error("refused in another namespace: " + got)
	}
}

// TestPolicyOfEachField: no field of a pod can be another than in the PodTemplate, there or missing.
func TestPolicyOfEachField(t *testing.T) {
	refusal := policy.Load(t, "2k8s-hub-host-steps")
	hubs := []string{"NodeName", "Tolerations", "PriorityClassName", "ActiveDeadlineSeconds"}
	typ := reflect.TypeFor[corev1.PodSpec]()
	seen := 0
	for i := range typ.NumField() {
		f := typ.Field(i)
		if slices.Contains(hubs, f.Name) || strings.HasPrefix(f.Tag.Get("json"), "-") {
			continue
		}
		seen++
		tmpl := example(t)
		more := jobOf(tmpl)
		field := reflect.ValueOf(&more.Spec.Template.Spec).Elem().Field(i)
		had := !field.IsZero()
		field.Set(other(field))
		if refusal(policy.HubUser, more, tmpl) == "" {
			t.Errorf("another %s is allowed", f.Name)
		}
		if had {
			continue
		}
		less := jobOf(tmpl)
		field = reflect.ValueOf(&tmpl.Template.Spec).Elem().Field(i)
		field.Set(other(field))
		if refusal(policy.HubUser, less, tmpl) == "" {
			t.Errorf("no %s is allowed", f.Name)
		}
	}
	if seen < 30 {
		t.Errorf("only %d fields", seen)
	}
}

// other returns a value of a field's type that is not the field's.
func other(v reflect.Value) reflect.Value {
	out := reflect.New(v.Type()).Elem()
	switch v.Kind() {
	case reflect.String:
		out.SetString(v.String() + "x")
	case reflect.Bool:
		out.SetBool(!v.Bool())
	case reflect.Int32, reflect.Int64:
		out.SetInt(v.Int() + 1)
	case reflect.Slice:
		out.Set(reflect.Append(v, reflect.Zero(v.Type().Elem())))
	case reflect.Map:
		out.Set(reflect.MakeMap(v.Type()))
		out.SetMapIndex(reflect.ValueOf("x").Convert(v.Type().Key()), reflect.New(v.Type().Elem()).Elem())
	case reflect.Pointer:
		out.Set(reflect.New(v.Type().Elem()))
		if !v.IsNil() {
			out.Elem().Set(other(v.Elem()))
		}
	default:
		panic("a field of kind " + v.Kind().String())
	}
	return out
}

// TestCheck: what the policy asks of a PodTemplate, 2k8s-hub says before.
func TestCheck(t *testing.T) {
	refusal := policy.Load(t, "2k8s-hub-host-steps")
	for name, c := range map[string]struct {
		change func(*corev1.PodTemplate, *corev1.PodSpec)
		// hubs is true for what the policy allows: 2k8s-hub overwrites it, or no pod would be made.
		hubs bool
	}{
		"revision":                     {func(o *corev1.PodTemplate, _ *corev1.PodSpec) { o.Labels = nil }, false},
		"restartPolicy":                {func(_ *corev1.PodTemplate, p *corev1.PodSpec) { p.RestartPolicy = corev1.RestartPolicyOnFailure }, false},
		"automountServiceAccountToken": {func(_ *corev1.PodTemplate, p *corev1.PodSpec) { p.AutomountServiceAccountToken = nil }, false},
		"nodeSelector":                 {func(_ *corev1.PodTemplate, p *corev1.PodSpec) { p.NodeSelector = nil }, false},
		"nodeName":                     {func(_ *corev1.PodTemplate, p *corev1.PodSpec) { p.NodeName = "x" }, true},
		"tolerations":                  {func(_ *corev1.PodTemplate, p *corev1.PodSpec) { p.Tolerations = []corev1.Toleration{} }, true},
		"priorityClassName":            {func(_ *corev1.PodTemplate, p *corev1.PodSpec) { p.PriorityClassName = "x" }, true},
		"activeDeadlineSeconds":        {func(_ *corev1.PodTemplate, p *corev1.PodSpec) { p.ActiveDeadlineSeconds = ptr.To[int64](1) }, true},
		"preemptionPolicy":             {func(_ *corev1.PodTemplate, p *corev1.PodSpec) { p.PreemptionPolicy = ptr.To(corev1.PreemptNever) }, true},
	} {
		tmpl := example(t)
		c.change(tmpl, &tmpl.Template.Spec)
		if err := hoststep.Check(tmpl); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
		if got := refusal(policy.HubUser, jobOf(tmpl), tmpl); (got == "") != c.hubs {
			t.Errorf("%s: the policy says %q", name, got)
		}
	}
}
