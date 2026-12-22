package convert

import (
	"context"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

var valid = map[string]string{keyImage: "convert:1", keyHubURL: "wss://hub.example:443/tunnel", keyNodeLabels: "example.com/a=b,topology.kubernetes.io/region=eu"}

func TestSettings(t *testing.T) {
	for _, c := range []struct{ key, value, want string }{
		{keyImage, "", "image is required"},
		{keyHubURL, "https://hub", "wss://"},
		{keyNodeLabels, "a", "node-labels: "},
		{keyNodeLabels, "a_/b=c", "node-labels: "},
		{keyNodeLabels, "a=b$(id)", "not allowed"},
		{keyNodeTaints, "a:Never", "<effect>"},
		{keyResolvConf, "/etc/a b", "not allowed"},
		{keyRenewCIDRs, "yes", "true or false"},
		{"hub", "x", "unknown key"},
	} {
		data := map[string]string{keyImage: valid[keyImage], keyHubURL: valid[keyHubURL], c.key: c.value}
		if _, err := parseSettings(data, edgev1.ModeConvert); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s=%q: %v, want %q", c.key, c.value, err, c.want)
		}
	}
	s, err := parseSettings(valid, edgev1.ModeConvert)
	if err != nil || len(s.taints) != 1 || s.taints[0].Key != edgev1.LabelEdgeRole {
		t.Fatalf("%+v, %v", s, err)
	}
	if s, err = parseSettings(map[string]string{keyImage: "a", keyHubURL: "wss://a", keyNodeTaints: ""}, edgev1.ModeConvert); err != nil || len(s.taints) != 0 {
		t.Errorf("no taints: %+v, %v", s, err)
	}
	c := fake.NewClientBuilder().Build()
	if _, err := ReadSettings(t.Context(), c, edgev1.ModeRevert); !IsInvalid(err) {
		t.Errorf("no ConfigMap: %v", err)
	}
}

// TestOwnKeys: a revert takes off all that is only a 2k8s-edge node's.
func TestOwnKeys(t *testing.T) {
	b, err := os.ReadFile("../../../api/edge/v1alpha1/well_known.go")
	if err != nil {
		t.Fatal(err)
	}
	stay := []string{"LabelSite", "LabelBuild", "LabelEdgeRole", "AnnotationNodeGroup", // of both kinds of nodes
		"AnnotationUpgrade", "AnnotationUpgradeCordon", "LabelSwitch", // the revert is still at work
		"LabelServiceSiteLocal", "LabelClusterDNS", "LabelNodeIP"} // not written by 2k8s-edge
	found := regexp.MustCompile(`(?m)^\t((?:Label|Annotation)\w+) += "(.*)"`).FindAllStringSubmatch(string(b), -1)
	for _, m := range found {
		if slices.Contains(ownKeys, m[2]) == slices.Contains(stay, m[1]) {
			t.Errorf("%s: is it to stay on a reverted node?", m[1])
		}
	}
	if len(found) < len(ownKeys) {
		t.Errorf("found %d", len(found))
	}
}

var tokenRE = regexp.MustCompile(`^[a-z0-9]{6}\.[a-z0-9]{16}$`)

func TestStart(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	j := &Jobs{Client: c, Reader: c}
	s, _ := parseSettings(valid, edgev1.ModeConvert)
	u := &edgev1.EdgeNodeUpgrade{ObjectMeta: metav1.ObjectMeta{Name: "u", UID: "u1"}, Spec: edgev1.EdgeNodeUpgradeSpec{
		Mode: edgev1.ModeConvert, Build: "2027.01", Versions: edgev1.Versions{Kubelet: "v1.34.2", KubeAPI: "0.9.0"}}}
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "n1", Labels: map[string]string{edgev1.LabelSite: "berlin", corev1.LabelTopologyZone: "berlin",
		"topology.kubernetes.io/region": "us", "other": "x"}}}
	now := time.Now()
	for range 2 { // again after an error
		if err := j.Start(t.Context(), s, u, n, now, now.Add(20*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	var job batchv1.Job
	key := key(u, n)
	if err := c.Get(t.Context(), key, &job); err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	env := map[string]string{}
	for _, e := range pod.Containers[0].Env {
		env[e.Name] = e.Value
	}
	if pod.NodeName != "a" || *pod.AutomountServiceAccountToken || *job.Spec.BackoffLimit != 0 || *job.Spec.ActiveDeadlineSeconds != 1200 ||
		env["NODE_LABELS"] != "example.com/a=b,topology.2you.io/site=berlin,topology.kubernetes.io/region=us,topology.kubernetes.io/zone=berlin" || env["NODE_TAINTS"] != defaultTaints {
		t.Errorf("Job %+v\n%v", job.Spec, env)
	}
	var own corev1.Secret
	if err := c.Get(t.Context(), key, &own); err != nil || len(own.OwnerReferences) != 1 {
		t.Fatalf("%v, %v", own.OwnerReferences, err)
	}
	var secrets corev1.SecretList
	if err := c.List(t.Context(), &secrets, client.InNamespace(metav1.NamespaceSystem)); err != nil {
		t.Fatal(err)
	}
	tokens := 0
	for _, sec := range secrets.Items {
		if !tokenRE.MatchString(sec.StringData["token-id"] + "." + sec.StringData["token-secret"]) {
			t.Error("not a bootstrap token")
		}
		if sec.StringData["token-id"]+"."+sec.StringData["token-secret"] == own.StringData["token"] {
			tokens++
		}
		exp, err := time.Parse(time.RFC3339, sec.StringData["expiration"])
		if err != nil || exp.Sub(now) > time.Hour || sec.StringData["auth-extra-groups"] != edgev1.BootstrapGroup || sec.Type != corev1.SecretTypeBootstrapToken {
			t.Errorf("bootstrap token %v, %v", sec.StringData["expiration"], err)
		}
	}
	if tokens != 1 {
		t.Errorf("%d Secrets hold the Job's token", tokens)
	}
	if strings.Contains(nodes.Encode(job), own.StringData["token"]) {
		t.Error("the token is in the Job")
	}

	u.UID, u.Spec = "u2", edgev1.EdgeNodeUpgradeSpec{Mode: edgev1.ModeRevert}
	if err := j.Start(t.Context(), s, u, n, now, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := c.List(t.Context(), &secrets); err != nil || len(secrets.Items) != 3 {
		t.Errorf("a revert made a token: %d Secrets, %v", len(secrets.Items), err)
	}
}

func TestResult(t *testing.T) {
	u := &edgev1.EdgeNodeUpgrade{ObjectMeta: metav1.ObjectMeta{Name: "u", UID: "u1"}, Spec: edgev1.EdgeNodeUpgradeSpec{Mode: edgev1.ModeRevert}}
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a"}}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: key(u, n).Name, Namespace: edgev1.Namespace, UID: "j1"}}
	pod := func(s corev1.ContainerState) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: edgev1.Namespace, Labels: map[string]string{labelNode: "a"}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{State: s}}}}
	}
	ended := func(msg string) corev1.ContainerState {
		return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Message: msg}}
	}
	for _, c := range []struct {
		state corev1.ContainerState
		done  bool
		want  Result
	}{
		{corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull"}}, false, Result{Found: true, Active: true, Detail: "ErrImagePull"}},
		{corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}, false, Result{Found: true, Active: true}},
		{corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull", Message: "no such image"}}, false, Result{Found: true, Active: true, Detail: "ErrImagePull: no such image"}},
		{ended("failed: no route\n"), true, Result{Found: true, Failure: "no route", Detail: "backoff"}},
		{ended(""), true, Result{Found: true, Detail: "backoff"}},
		{ended("1\n2\n3\nconvert: no result\n"), true, Result{Found: true, Detail: "2; 3; convert: no result"}},
	} {
		j := job.DeepCopy()
		if c.done {
			j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Message: "backoff"}}
		}
		older := pod(ended("failed: of an older Job"))
		older.Name, older.OwnerReferences[0].UID = "z", "j0"
		cl := fake.NewClientBuilder().WithObjects(j, pod(c.state), older).Build()
		if got, err := (&Jobs{Client: cl, Reader: cl}).Result(t.Context(), u, n); err != nil || got != c.want {
			t.Errorf("%+v, %v, want %+v", got, err, c.want)
		}
	}
	untouched := pod(corev1.ContainerState{})
	untouched.Status.ContainerStatuses = nil
	for want, objs := range map[string][]client.Object{
		"its Job has no pod yet": {job},
		"the node has not started the pod " + untouched.Name + " of its Job": {job, untouched},
	} {
		cl := fake.NewClientBuilder().WithObjects(objs...).Build()
		if got, err := (&Jobs{Client: cl, Reader: cl}).Result(t.Context(), u, n); err != nil || got != (Result{Found: true, Active: true, Detail: want}) {
			t.Errorf("%+v, %v, want %q", got, err, want)
		}
	}
	cl := fake.NewClientBuilder().Build()
	if got, err := (&Jobs{Client: cl, Reader: cl}).Result(t.Context(), u, n); err != nil || got != (Result{}) {
		t.Errorf("a Job that is gone: %+v, %v", got, err)
	}
}

// TestForgedRecord: what a node writes into its record itself gives it nothing.
func TestForgedRecord(t *testing.T) {
	s, _ := parseSettings(valid, edgev1.ModeConvert)
	quarantine := corev1.Taint{Key: "example.com/quarantine", Effect: corev1.TaintEffectNoSchedule}
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: corev1.NodeSpec{Taints: []corev1.Taint{quarantine}}}
	s.Prepare(n)
	n.Annotations[edgev1.AnnotationConversion] = nodes.Encode(record{Labels: map[string]string{"node-restriction.kubernetes.io/secret": "yes"}, Taints: []corev1.Taint{quarantine}})
	become2k8sEdge(n)
	if !nodes.IsEdge(n) || n.Labels["node-restriction.kubernetes.io/secret"] != "" {
		t.Errorf("labels %v", n.Labels)
	}
	becomeKubeEdge(n)
	if !nodes.HasTaint(n, &quarantine) || nodes.IsEdge(n) || nodes.IsConversion(n) {
		t.Errorf("%v %v", n.Labels, n.Spec.Taints)
	}
}

// TestNodeFollowsItsKubelet has a Node through a conversion and back.
func TestNodeFollowsItsKubelet(t *testing.T) {
	s, _ := parseSettings(valid, edgev1.ModeConvert)
	before := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a", Labels: map[string]string{edgev1.LabelBuild: "2026.12",
		"topology.kubernetes.io/region": "us", edgev1.LabelEdgeRole: ""}, Annotations: map[string]string{"example.com/x": "y"}},
		Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: edgev1.LabelEdgeRole, Effect: corev1.TaintEffectNoSchedule}}}}
	n := before.DeepCopy()
	s.Prepare(n)
	n.Status.NodeInfo.KubeletVersion = "v1.34.2"
	c := fake.NewClientBuilder().WithScheme(nodes.Scheme()).WithObjects(n).WithStatusSubresource(n).Build()
	reconcile := func(version string) *corev1.Node {
		t.Helper()
		var n corev1.Node
		key := client.ObjectKey{Name: "a"}
		if err := c.Get(t.Context(), key, &n); err != nil {
			t.Fatal(err)
		}
		n.Status.NodeInfo.KubeletVersion = version
		if err := c.Status().Update(t.Context(), &n); err != nil {
			t.Fatal(err)
		}
		r := &NodeReconciler{Client: c}
		for range 3 {
			if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatal(err)
			}
		}
		if err := c.Get(t.Context(), key, &n); err != nil {
			t.Fatal(err)
		}
		return &n
	}
	got := reconcile("v1.33.0-kubeedge-v1.20.0")
	if nodes.IsEdge(got) {
		t.Fatal("changed before the switch")
	}
	got = reconcile("v1.34.2")
	if !nodes.IsEdge(got) || got.Labels["example.com/a"] != "b" || got.Labels["topology.kubernetes.io/region"] != "us" || len(got.Spec.Taints) != 2 {
		t.Fatalf("converted: %v %v", got.Labels, got.Spec.Taints)
	}
	got.Labels[edgev1.LabelBuild] = "2027.01"
	got.Annotations[edgev1.AnnotationVersion] = "{}"
	if err := c.Update(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	got.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady}, {Type: "EdgeConnected"}, {Type: edgev1.ConditionEdgeSoftwareCurrent}}
	if err := c.Status().Update(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	Settle(got)
	if err := c.Update(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	// Only the node says so: no revert is under way.
	if got = reconcile("v1.33.0-kubeedge-v1.20.0"); !nodes.IsEdge(got) || len(got.Spec.Taints) != 2 {
		t.Fatalf("a node took its own taints off: %v", got.Spec.Taints)
	}
	PrepareRevert(got)
	if err := c.Update(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	got = reconcile("v1.33.0-kubeedge-v1.20.0")
	if nodes.Encode(got.Labels) != nodes.Encode(before.Labels) || nodes.Encode(got.Annotations) != nodes.Encode(before.Annotations) ||
		!slices.Equal(got.Spec.Taints, before.Spec.Taints) || len(got.Status.Conditions) != 1 {
		t.Errorf("reverted: %v\n%v\n%v\n%v", got.Labels, got.Annotations, got.Spec.Taints, got.Status.Conditions)
	}
}

// TestStartAgain: a try whose end 2k8s-hub could not note makes no other token.
func TestStartAgain(t *testing.T) {
	tokens := 0
	c := interceptor.NewClient(fake.NewClientBuilder().Build(), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			var how client.CreateOptions
			how.ApplyOptions(opts)
			if err := c.Get(ctx, client.ObjectKeyFromObject(o), o.DeepCopyObject().(client.Object)); len(how.DryRun) > 0 && err == nil {
				return apierrors.NewAlreadyExists(corev1.Resource("secrets"), o.GetName()) // as the apiserver does
			}
			if o.GetNamespace() == metav1.NamespaceSystem && len(how.DryRun) == 0 {
				tokens++
			}
			return c.Create(ctx, o, opts...)
		}})
	u := &edgev1.EdgeNodeUpgrade{ObjectMeta: metav1.ObjectMeta{Name: "u", UID: "u"}, Spec: edgev1.EdgeNodeUpgradeSpec{Mode: edgev1.ModeConvert}}
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "n"}}
	now := time.Now()
	for range 3 {
		if err := (&Jobs{Client: c, Reader: c}).Start(t.Context(), &Settings{image: "x"}, u, n, now, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if tokens != 1 {
		t.Errorf("%d tokens", tokens)
	}
}
