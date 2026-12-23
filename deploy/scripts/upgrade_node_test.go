package scripts

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authnv1 "k8s.io/api/authentication/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/apitest"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

const (
	taint  = "example.com/maintenance"
	before = "edge.2you.io/version-before"
)

// wrapper counts the calls of kubectl. At the n-th it ends the script, before or after the call.
const wrapper = `#!/bin/sh
d=${0%/*}/..
echo "$*" | tr "\n" " " | cut -c 1-250 >>$d/calls
if [ -e $d/stop ] && read -r n signal when <$d/stop; then
	n=$((n - 1))
	echo "$n $signal $when" >$d/stop
	if [ $n = 0 ]; then
		rm $d/stop
		[ $when = before ] || $KUBECTL "$@" >/dev/null 2>&1
		if [ $signal = KILL ]; then kill -9 0; fi
		kill -$signal $(cat $d/pid)
		[ $when = before ] || exit 1
	fi
fi
exec $KUBECTL "$@"
`

type cluster struct {
	t       *testing.T
	api     *apitest.Server
	dir     string
	kubectl string
	script  string
	out     map[string]string
	log     string
	// agent is what the node agent does with a target: "" installs it, "fails" goes back, "sleeps" does nothing.
	agent, step string
}

func newCluster(t *testing.T, script string) *cluster {
	kubectl, err := exec.LookPath("kubectl")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal(err)
		}
		t.Skip("needs kubectl")
	}
	c := &cluster{t: t, api: apitest.New(), dir: t.TempDir(), kubectl: kubectl, script: script}
	c.api.Users["admin"] = authnv1.UserInfo{Username: "admin"}
	srv := httptest.NewUnstartedServer(c.api)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	c.write("kubeconfig", fmt.Sprintf(`{"apiVersion": "v1", "kind": "Config", "current-context": "x", "contexts": [{"name": "x", "context": {"cluster": "x", "user": "x"}}],
		"clusters": [{"name": "x", "cluster": {"server": %q, "insecure-skip-tls-verify": true}}], "users": [{"name": "x", "user": {"token": "admin"}}]}`, srv.URL))
	c.write("bin/kubectl", wrapper)
	return c
}

func (c *cluster) write(name, content string) {
	c.t.Helper()
	p := filepath.Join(c.dir, name)
	syscall.ForkLock.RLock() // else "text file busy"
	defer syscall.ForkLock.RUnlock()
	if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(content), 0o755)); err != nil {
		c.t.Fatal(err)
	}
}

func (c *cluster) calls() string {
	b, _ := os.ReadFile(filepath.Join(c.dir, "calls"))
	return string(b)
}

// run runs the script, and returns its exit code.
func (c *cluster) run(args ...string) int {
	c.t.Helper()
	_ = os.Remove(filepath.Join(c.dir, "calls"))
	cmd := exec.Command("sh", append([]string{"-c", `echo $$ >"$0/pid"; exec sh "$@"`, c.dir, c.script}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), "PATH="+c.dir+"/bin:"+os.Getenv("PATH"), "KUBECTL="+c.kubectl, "KUBECONFIG="+c.dir+"/kubeconfig",
		"KUBECACHEDIR="+c.dir+"/cache", "TMPDIR="+c.t.TempDir(), "UPGRADE_TEST_POLL=0.1", "UPGRADE_TEST_GRACE=2", "NODE_TEST_POLL=0.1")
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = time.Second // a child that outlives a killed script
	_ = cmd.Run()
	c.out, c.log = map[string]string{}, stdout.String()+stderr.String()
	last := ""
	for l := range strings.Lines(stdout.String()) {
		k, v, ok := strings.Cut(strings.TrimSuffix(l, "\n"), "=")
		if !ok {
			c.t.Errorf("not key=value: %q", l)
		}
		c.out[k], last = v, k
	}
	code := cmd.ProcessState.ExitCode()
	if code >= 0 && last != "reason" {
		c.t.Errorf("exit code %d, and the last line is %q\n%s", code, last, c.log)
	}
	return code
}

// want runs the script and checks how it ends.
func (c *cluster) want(code int, reason string, args ...string) {
	c.t.Helper()
	got := c.run(args...)
	states := []string{"done", "unknown", "refused", "failed", "unfinished", "unreachable"}
	if got != code || c.out["state"] != states[code] || !strings.Contains(c.out["reason"], reason) {
		c.t.Fatalf("exit code %d, want %d and %q:\n%s\n%s", got, code, reason, c.log, c.calls())
	}
}

func (c *cluster) node() *corev1.Node {
	c.t.Helper()
	n := &corev1.Node{}
	if !c.api.Get(apitest.Nodes, "", "edge-1", n) {
		c.t.Fatal("no Node")
	}
	return n
}

func (c *cluster) edit(f func(*corev1.Node)) { apitest.Edit(c.api, apitest.Nodes, "", "edge-1", f) }

func setCondition(n *corev1.Node, typ, status, reason, msg string) {
	nodes.SetCondition(n, corev1.NodeCondition{Type: corev1.NodeConditionType(typ), Status: corev1.ConditionStatus(status), Reason: reason, Message: msg}, metav1.Now())
}

func versions(kubelet, kubeAPI string) edgev1.Versions {
	return edgev1.Versions{Kubelet: kubelet, KubeAPI: kubeAPI}
}

const sums = "%064d  kubelet-v1.34.2-linux-amd64\n%064d  2k8s-kube-api-0.9.0-linux-amd64\n"

// newUpgrade has a node with applications and DaemonSets, a build for it, and what works on them.
func newUpgrade(t *testing.T) *cluster {
	c := newCluster(t, "upgrade-node.sh")
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge-1", Labels: map[string]string{edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge, edgev1.LabelBuild: "old", "a": "b"},
		Annotations: map[string]string{"note": "of \"others\"\nready=\"False\"", edgev1.AnnotationVersion: nodes.Encode(versions("v1.33.0", "0.8.0"))}},
		Spec:   corev1.NodeSpec{Taints: []corev1.Taint{{Key: edgev1.LabelEdgeRole, Effect: corev1.TaintEffectNoSchedule}, {Key: "x", Value: "y", Effect: corev1.TaintEffectNoExecute}}},
		Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{Architecture: "amd64"}}}
	setCondition(n, "Ready", "True", "", "")
	setCondition(n, edgev1.ConditionEdgeConnected, "True", "", "")
	setCondition(n, edgev1.ConditionEdgeSoftwareCurrent, "True", "Current", "")
	c.api.Put(n)
	c.api.Put(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: edgev1.Namespace, Name: edgev1.ArtifactsName},
		Data: map[string]string{"new": fmt.Sprintf(sums, 1, 2), "half": "", "bad": strings.Split(fmt.Sprintf(sums, 1, 2), "\n")[0]}})
	c.api.Put(c.pod("web", "ReplicaSet"))
	c.api.Put(c.pod("agent", "DaemonSet"))
	stays := c.pod("cni", "DaemonSet")
	stays.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
	c.api.Put(stays)
	done := c.pod("finished", "")
	done.Status.Phase = corev1.PodSucceeded
	c.api.Put(done)
	c.template("r1", nil)
	stop, stopped := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(stop); <-stopped })
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
				c.work()
			}
		}
	}()
	return c
}

func (c *cluster) pod(name, owner string) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}, Spec: corev1.PodSpec{NodeName: "edge-1"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	if owner != "" {
		p.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: owner, Name: name, UID: "1", Controller: ptr.To(true)}}
	}
	if owner == "DaemonSet" { // kubectl drain asks for it
		c.api.Put(&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}})
	}
	return p
}

func (c *cluster) template(revision string, f func(*corev1.PodSpec)) {
	objs := apitest.Decode(c.t, "../host-step/example.yaml")
	t := objs[slices.IndexFunc(objs, func(o runtime.Object) bool { _, ok := o.(*corev1.PodTemplate); return ok })].(*corev1.PodTemplate)
	t.Labels["edge.2you.io/host-step"] = revision
	t.Template.Spec.Containers[0].Command = []string{"sh", "-c", `echo "a" && [ 1 -lt 2 ] >\dev`}
	if f != nil {
		f(&t.Template.Spec)
	}
	c.api.Put(t)
}

// work is the node agent, the DaemonSet and the Job controllers.
func (c *cluster) work() {
	var n corev1.Node
	if !c.api.Get(apitest.Nodes, "", "edge-1", &n) {
		return
	}
	var agent, step string
	c.api.Change(func() { agent, step = c.agent, c.step })
	c.edit(func(n *corev1.Node) {
		target, ok := decode[edgev1.Target](n, edgev1.AnnotationTargetVersion)
		have, _ := decode[edgev1.Versions](n, edgev1.AnnotationVersion)
		switch {
		case !ok || have.Has(target.Versions) || agent == "sleeps":
		case agent == "fails":
			nodes.SetAnnotation(n, edgev1.AnnotationFailedTarget, nodes.Encode(target))
			setCondition(n, edgev1.ConditionEdgeSoftwareCurrent, "False", "RolledBack", "it did \"not\" start\nstate=done")
		default:
			if have.Containerd != "" { // else its agent does not know of them
				target.Containerd, target.Runc = cmp.Or(target.Containerd, have.Containerd), cmp.Or(target.Runc, have.Runc)
			}
			nodes.SetAnnotation(n, edgev1.AnnotationVersion, nodes.Encode(target.Versions))
			setCondition(n, "Ready", "True", "", "")
		}
	})
	if hasTaint(&n, taint) {
		c.api.Delete(apitest.Pods, "default", "agent")
	} else if !c.api.Get(apitest.Pods, "default", "agent", &corev1.Pod{}) && agent != "no pods" {
		c.api.Put(c.pod("agent", "DaemonSet"))
	}
	for _, j := range apitest.List[batchv1.Job](c.api, apitest.Jobs) {
		if len(j.Status.Conditions) > 0 || step == "hangs" {
			continue
		}
		cond := batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}
		if step == "fails" {
			cond.Type = batchv1.JobFailed
			p := c.pod(j.Name, "Job")
			p.Namespace, p.Labels = j.Namespace, map[string]string{"job-name": j.Name}
			p.Status = corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 3, Message: "first\nno such \"table\"\n"}}}}}
			c.api.Put(p)
		}
		apitest.Edit(c.api, apitest.Jobs, j.Namespace, j.Name, func(j *batchv1.Job) { j.Status.Conditions = append(j.Status.Conditions, cond) })
	}
}

var (
	basic = []string{"--node", "edge-1", "--build", "new", "--kubelet", "v1.34.2", "--kube-api", "0.9.0", "--id", "run/1", "--settle", "0s"}
	full  = append(slices.Clone(basic), "--drain", "--evict-daemonsets", taint, "--host-step", "r1")
)

// clean checks that nothing of a run is left on the Node.
func (c *cluster) clean() {
	c.t.Helper()
	n := c.node()
	for _, k := range []string{"2you.io/upgrade-cordon", before, taint + "-daemonsets"} {
		if v, ok := n.Annotations[k]; ok {
			c.t.Errorf("%s=%s is left", k, v)
		}
	}
	if n.Spec.Unschedulable || len(n.Spec.Taints) != 2 || n.Spec.Taints[1].Value != "y" || n.Labels["a"] != "b" || !strings.Contains(n.Annotations["note"], "others") {
		c.t.Errorf("the Node: %+v %+v", n.ObjectMeta, n.Spec)
	}
}

func (c *cluster) upgraded() {
	c.t.Helper()
	c.clean()
	n := c.node()
	if v, _ := decode[edgev1.Versions](n, edgev1.AnnotationVersion); v != versions("v1.34.2", "0.9.0") || n.Labels[edgev1.LabelBuild] != "new" {
		c.t.Errorf("version %+v, labels %v", v, n.Labels)
	}
}

func (c *cluster) untouched() {
	c.t.Helper()
	c.clean()
	n := c.node()
	if _, ok := n.Annotations[edgev1.AnnotationTargetVersion]; ok || n.Labels[edgev1.LabelBuild] != "old" || n.Labels[edgev1.LabelHostStep] != "" {
		c.t.Errorf("%+v", n.ObjectMeta)
	}
}

func TestUpgrade(t *testing.T) {
	t.Parallel()
	c := newUpgrade(t)
	c.want(0, "", full...)
	c.upgraded()
	if c.node().Labels[edgev1.LabelHostStep] != "r1" || !strings.Contains(c.calls(), "drain") || c.api.Get(apitest.Pods, "default", "web", &corev1.Pod{}) {
		t.Errorf("no step or no drain:\n%s", c.calls())
	}
	if c.out["node"] != "edge-1" || c.out["id"] != "run/1" {
		t.Errorf("%v", c.out)
	}
	j := apitest.List[batchv1.Job](c.api, apitest.Jobs)[0]
	p := j.Spec.Template
	if p.Spec.NodeName != "edge-1" || len(p.Spec.Tolerations) != 1 || p.Spec.Containers[0].Command[2] != `echo "a" && [ 1 -lt 2 ] >\dev` || *p.Spec.ActiveDeadlineSeconds != 1200 ||
		p.Annotations["edge.2you.io/host-step"] != "r1" || p.Annotations["edge.2you.io/build"] != "new" || p.Annotations["edge.2you.io/deadline"] == "" || *j.Spec.BackoffLimit != 0 {
		t.Errorf("the Job: %+v", j.Spec)
	}
	// Once more there is nothing to do, not even a cordon.
	c.edit(func(n *corev1.Node) { n.Labels[edgev1.LabelBuild] = "same versions" })
	c.want(0, "", full...)
	c.upgraded()
	if calls := c.calls(); strings.Contains(calls, "drain") || strings.Contains(calls, "unschedulable\":true") || strings.Contains(calls, "create") {
		t.Errorf("calls:\n%s", calls)
	}
	// Another step takes nothing off the node.
	c.template("r2", nil)
	c.want(0, "", full...) // it has had r1, whatever the PodTemplate is now
	c.want(0, "", append(slices.Clone(full), "--host-step", "r2")...)
	if c.node().Labels[edgev1.LabelHostStep] != "r2" || strings.Contains(c.calls(), "drain") {
		t.Errorf("calls:\n%s", c.calls())
	}
	c.upgraded()
}

func TestNoID(t *testing.T) {
	t.Parallel()
	c := newUpgrade(t)
	c.want(0, "", "--node", "edge-1", "--build", "new", "--kubelet", "v1.34.2", "--kube-api", "0.9.0")
	if c.out["id"] == "" {
		t.Error("no id")
	}
	if strings.Contains(c.calls(), "drain") {
		t.Error("it was drained, unasked")
	}
	c.upgraded()
}

func TestCordonOfOthers(t *testing.T) {
	t.Parallel()
	c := newUpgrade(t)
	c.edit(func(n *corev1.Node) { n.Spec.Unschedulable = true })
	c.want(0, "", full...)
	if !c.node().Spec.Unschedulable {
		t.Error("it was uncordoned")
	}
}

func TestRefused(t *testing.T) {
	t.Parallel()
	spec := func(f func(*corev1.PodSpec)) func(*cluster) {
		return func(c *cluster) { c.template("r1", f) }
	}
	node := func(f func(*corev1.Node)) func(*cluster) { return func(c *cluster) { c.edit(f) } }
	for _, tt := range []struct {
		want    string
		prepare func(*cluster)
		args    []string
	}{
		{"there is no Node edge-1", func(c *cluster) { c.api.Delete(apitest.Nodes, "", "edge-1") }, nil},
		{"not a 2k8s-edge node", node(func(n *corev1.Node) { delete(n.Labels, edgev1.LabelEdgeAgent) }), nil},
		{"has no build none", nil, []string{"--build", "none"}},
		{"has no sum for 2k8s-kube-api-0.9.0-linux-amd64", nil, []string{"--build", "bad"}},
		{"has no sum for kubelet-v1.34.3-linux-amd64", nil, []string{"--kubelet", "v1.34.3"}},
		{"is of revision r1, not r2", nil, []string{"--host-step", "r2"}},
		{"there is no PodTemplate a/b", nil, []string{"--host-step-template", "a/b"}},
		{"restartPolicy must be Never", spec(func(s *corev1.PodSpec) { s.RestartPolicy = "" }), nil},
		{"automountServiceAccountToken must be false", spec(func(s *corev1.PodSpec) { s.AutomountServiceAccountToken = nil }), nil},
		{"nodeSelector must have", spec(func(s *corev1.PodSpec) { s.NodeSelector = nil }), nil},
		{"tolerations", spec(func(s *corev1.PodSpec) { s.Tolerations = []corev1.Toleration{{Operator: "Exists"}} }), nil},
		{"preemptionPolicy", spec(func(s *corev1.PodSpec) { s.Priority = ptr.To[int32](1) }), nil},
		{"of someone else", node(func(n *corev1.Node) {
			n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: taint, Effect: corev1.TaintEffectNoExecute})
		}), nil},
		{"--node must be", nil, []string{"--node", "a b"}},
		{"--build", nil, []string{"--build", `x"`}},
		{"--id must be", nil, []string{"--id", "a b"}},
		{"is not a time", nil, []string{"--drain-timeout", "1d"}},
		{"is not a time", nil, []string{"--drain-timeout", "1m1"}},
		{"is not a time", nil, []string{"--drain-timeout", "08m"}},
		{"must be more than 0", nil, []string{"--drain-timeout", "0"}},
		{"unknown option --force", nil, []string{"--force", "x"}},
		{"--id needs a value", nil, []string{"--id"}},
		{"neither a version such as", nil, []string{"--containerd", "v2.3.8"}},
		{"it takes no pods off", nil, []string{"--drain", "--evict-daemonsets", taint, "--containerd", "host", "--repair"}},
		{"--no-wait goes with none", nil, []string{"--no-wait"}},
	} {
		t.Run(tt.want, func(t *testing.T) {
			t.Parallel()
			c := newUpgrade(t)
			if tt.prepare != nil {
				tt.prepare(c)
			}
			c.want(2, tt.want, append(slices.Clone(full), tt.args...)...)
			if strings.Contains(c.calls(), "patch") {
				t.Errorf("something was changed:\n%s", c.calls())
			}
		})
	}
	t.Run("no drain", func(t *testing.T) {
		t.Parallel()
		newUpgrade(t).want(2, "needs --drain", append(slices.Clone(basic), "--evict-daemonsets", taint)...)
	})
}

func TestUnreachable(t *testing.T) {
	t.Parallel()
	for want, f := range map[string]func(n *corev1.Node){
		"the node has no tunnel":  func(n *corev1.Node) { setCondition(n, edgev1.ConditionEdgeConnected, "False", "Autonomous", "") },
		"the node is not Ready":   func(n *corev1.Node) { setCondition(n, "Ready", "Unknown", "", "") },
		"the node has no tunnel ": func(n *corev1.Node) { n.Status.Conditions = n.Status.Conditions[:1] },
	} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			c := newUpgrade(t)
			c.edit(f)
			c.want(5, strings.TrimSpace(want), full...)
			c.untouched()
			// The agent does not work without a tunnel, but its target is there.
			c.becomes("sleeps", "")
			c.want(4, "the target is set", append(slices.Clone(basic), "--no-wait")...)
			if strings.Contains(want, "tunnel") {
				c.want(4, "the target is set", append(slices.Clone(basic), "--no-wait")...)
				c.want(5, "the node has no tunnel", full...)
				c.edit(func(n *corev1.Node) { setCondition(n, edgev1.ConditionEdgeConnected, "True", "", "") })
			}
			c.becomes("", "")
			c.want(0, "", full...)
			c.upgraded()
		})
	}
}

// TestJustJoined waits for the condition that 2k8s-hub writes a little later.
func TestJustJoined(t *testing.T) {
	t.Parallel()
	c := newUpgrade(t)
	c.edit(func(n *corev1.Node) { n.Status.Conditions = n.Status.Conditions[:1] })
	time.AfterFunc(time.Second, func() {
		c.edit(func(n *corev1.Node) { setCondition(n, edgev1.ConditionEdgeConnected, "True", "", "") })
	})
	c.want(0, "", basic...)
	c.upgraded()
}

func TestRepair(t *testing.T) {
	t.Parallel()
	c := newUpgrade(t)
	c.edit(func(n *corev1.Node) { setCondition(n, "Ready", "False", "", "") })
	c.want(0, "", append(slices.Clone(full), "--repair")...)
	c.upgraded()
	if c.node().Labels[edgev1.LabelHostStep] != "r1" || strings.Contains(c.calls(), "drain") {
		t.Errorf("calls:\n%s", c.calls())
	}
}

func (c *cluster) becomes(agent, step string) {
	c.api.Change(func() { c.agent, c.step = agent, step })
}

func TestRolledBack(t *testing.T) {
	t.Parallel()
	c := newUpgrade(t)
	c.becomes("fails", "")
	c.want(3, `RolledBack: it did "not" start state=done`, full...)
	c.clean()
	want := edgev1.Target{Build: "old", Versions: versions("v1.33.0", "0.8.0")}
	if got, _ := decode[edgev1.Target](c.node(), edgev1.AnnotationTargetVersion); got != want || c.node().Labels[edgev1.LabelBuild] != "old" {
		t.Errorf("target %+v", got)
	}
	c.want(3, "has failed on the node already", full...)
	c.becomes("", "")
	c.want(0, "", append(slices.Clone(full), "--id", "2")...)
	c.upgraded()
}

func TestOutOfTime(t *testing.T) {
	t.Parallel()
	c := newUpgrade(t)
	c.becomes("sleeps", "")
	c.want(4, "not Ready on kubelet v1.34.2", append(slices.Clone(full), "--node-timeout", "2s")...)
	if n := c.node(); n.Spec.Unschedulable || n.Annotations[before] == "" || n.Annotations[edgev1.AnnotationTargetVersion] == "" {
		t.Errorf("%+v", n)
	}
	c.becomes("", "")
	c.want(0, "", append(slices.Clone(full), "--id", "2")...)
	c.upgraded()
}

// TestLeftNote: the way back from a target is to what the node ran just before it, not to what an earlier run has noted.
func TestLeftNote(t *testing.T) {
	t.Parallel()
	c := newUpgrade(t)
	c.edit(func(n *corev1.Node) {
		n.Annotations[edgev1.AnnotationTargetVersion] = nodes.Encode(edgev1.Target{Upgrade: "0", Build: "x", Versions: versions("v1.33.0", "0.8.0")})
		n.Annotations[before] = nodes.Encode(edgev1.Target{Build: "older", Versions: versions("v1.32.0", "0.7.0")})
	})
	c.becomes("fails", "")
	c.want(3, "RolledBack", basic...)
	want := edgev1.Target{Build: "old", Versions: versions("v1.33.0", "0.8.0")}
	if got, _ := decode[edgev1.Target](c.node(), edgev1.AnnotationTargetVersion); got != want {
		t.Errorf("target %+v", got)
	}
}

func TestDrainFails(t *testing.T) {
	t.Parallel()
	c := newUpgrade(t)
	c.api.Put(c.pod("alone", ""))
	c.want(3, "drain: ", full...)
	if !strings.Contains(c.out["reason"], "default/alone") || !c.api.Get(apitest.Pods, "default", "web", &corev1.Pod{}) {
		t.Errorf("%s", c.log)
	}
	c.untouched()
	c.api.Delete(apitest.Pods, "default", "alone")
	c.api.Change(func() {
		c.api.Admit = func(w apitest.Write) error {
			if w.Subresource == "eviction" {
				return apierrors.NewTooManyRequests("a PodDisruptionBudget", 1)
			}
			return nil
		}
	})
	c.want(3, "drain: ", append(slices.Clone(full), "--drain-timeout", "2s")...)
	c.untouched()
}

func TestDaemonSets(t *testing.T) {
	t.Parallel()
	c := newUpgrade(t)
	static := c.pod("static", "Node")
	static.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "x"}
	c.api.Put(static)
	c.want(3, "the static pod default/static", full...)
	c.untouched()
	c.api.Delete(apitest.Pods, "default", "static")
	broken := c.pod("broken", "DaemonSet")
	broken.Status.Conditions = nil
	c.api.Put(broken)
	c.want(3, "pods left 2s after the taint example.com/maintenance: default/broken", append(slices.Clone(full), "--drain-timeout", "2s")...)
	c.untouched()
	c.api.Delete(apitest.Pods, "default", "broken")
	for !c.api.Get(apitest.Pods, "default", "agent", &corev1.Pod{}) { // the DaemonSet's, after the taint
		time.Sleep(10 * time.Millisecond)
	}
	c.becomes("no pods", "")
	c.want(0, "", full...) // it is gone, and that is logged
	if !strings.Contains(c.log, "DaemonSet default/agent has no pod on the node now") {
		t.Error(c.log)
	}
}

func TestStepFails(t *testing.T) {
	t.Parallel()
	c := newUpgrade(t)
	c.becomes("", "fails")
	c.want(3, `host step: first; no such "table"`, full...)
	c.untouched()
	c.becomes("", "hangs")
	c.once(func() bool {
		return slices.ContainsFunc(apitest.List[batchv1.Job](c.api, apitest.Jobs), func(j batchv1.Job) bool { return len(j.Status.Conditions) == 0 })
	}, func() { c.signal(syscall.SIGTERM) })
	c.want(4, "stopped", full...)
	if !strings.Contains(c.out["reason"], "may still run in the Job host-step-") {
		t.Error(c.out["reason"])
	}
	c.untouched()
	jobs := len(apitest.List[batchv1.Job](c.api, apitest.Jobs))
	c.becomes("", "")
	c.want(0, "", append(slices.Clone(full), "--id", "2")...)
	c.upgraded()
	if n := len(apitest.List[batchv1.Job](c.api, apitest.Jobs)); n > jobs+1 {
		t.Errorf("%d Jobs", n)
	}
}

// once does something as soon as the script has come to a point.
func (c *cluster) once(there func() bool, do func()) {
	go func() {
		for c.t.Context().Err() == nil {
			if there() {
				do()
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
}

func (c *cluster) hasTarget() bool { return c.node().Annotations[edgev1.AnnotationTargetVersion] != "" }

func hasTaint(n *corev1.Node, key string) bool {
	return slices.ContainsFunc(n.Spec.Taints, func(t corev1.Taint) bool { return t.Key == key && t.Effect == corev1.TaintEffectNoExecute })
}

func (c *cluster) signal(s syscall.Signal) {
	b, _ := os.ReadFile(filepath.Join(c.dir, "pid"))
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	_ = syscall.Kill(pid, s)
}

// TestRelease takes off only what the run with the id has put on.
func TestRelease(t *testing.T) {
	t.Parallel()
	c := newUpgrade(t)
	c.becomes("sleeps", "")
	c.once(c.hasTarget, func() { c.signal(syscall.SIGKILL) })
	if code := c.run(full...); code >= 0 || !c.node().Spec.Unschedulable || len(c.node().Spec.Taints) != 3 {
		t.Fatalf("exit code %d, %+v\n%s", code, c.node().Spec, c.log)
	}
	c.want(0, "", "release", "--node", "edge-1", "--id", "2")
	if !c.node().Spec.Unschedulable || len(c.node().Spec.Taints) != 3 {
		t.Error("it has released another run's")
	}
	c.want(0, "", "release", "--node", "edge-1", "--id", "run/1")
	c.edit(func(n *corev1.Node) { delete(n.Annotations, before) })
	c.clean()
	c.edit(func(n *corev1.Node) { delete(n.Labels, edgev1.LabelEdgeAgent) })
	c.want(2, "not a 2k8s-edge node", "release", "--node", "edge-1", "--id", "run/1")
}

// TestTaintOfOthers: a run that is done takes off the taint of one that was killed.
func TestTaintOfOthers(t *testing.T) {
	t.Parallel()
	c := newUpgrade(t)
	c.edit(func(n *corev1.Node) {
		n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: taint, Value: "upgrade-123", Effect: corev1.TaintEffectNoExecute})
		n.Annotations[taint+"-daemonsets"] = "default/agent"
		n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: "theirs", Value: "upgrade-2027", Effect: corev1.TaintEffectNoExecute})
	})
	c.want(0, "", basic...)
	if n := c.node(); !slices.ContainsFunc(n.Spec.Taints, func(t corev1.Taint) bool { return t.Key == "theirs" }) {
		t.Errorf("taints %v", n.Spec.Taints)
	}
	c.edit(func(n *corev1.Node) {
		n.Spec.Taints = slices.DeleteFunc(n.Spec.Taints, func(t corev1.Taint) bool { return t.Key == "theirs" })
	})
	c.upgraded()
}

// TestRuntime: containerd and runc change with the pods off, stay if not named, and go back to those of before.
func TestRuntime(t *testing.T) {
	t.Parallel()
	c := newUpgrade(t)
	with := func(id string, more ...string) []string {
		return append(append(slices.Clone(basic), "--id", id, "--drain", "--evict-daemonsets", taint), more...)
	}
	has := func(containerd, runc string) {
		t.Helper()
		c.clean()
		v, _ := decode[edgev1.Versions](c.node(), edgev1.AnnotationVersion)
		if want := (edgev1.Versions{Kubelet: "v1.34.2", KubeAPI: "0.9.0", Containerd: containerd, Runc: runc}); v != want {
			t.Errorf("%+v, want %+v", v, want)
		}
	}
	c.api.Put(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: edgev1.Namespace, Name: edgev1.ArtifactsName}, Data: map[string]string{
		"new": fmt.Sprintf(sums+"%064d  containerd-2.3.8-linux-amd64.tar.gz\n%064d  containerd-2.3.9-linux-amd64.tar.gz\n%064d  runc-1.5.3-linux-amd64\n", 1, 2, 3, 4, 5)}})
	c.want(2, "need --drain and --evict-daemonsets", append(slices.Clone(basic), "--drain", "--runc", "1.5.3")...)
	reported := c.node().Annotations[edgev1.AnnotationVersion]
	c.edit(func(n *corev1.Node) { delete(n.Annotations, edgev1.AnnotationVersion) })
	c.want(5, "not reported its versions", with("a", "--containerd", "2.3.8")...)
	c.edit(func(n *corev1.Node) { n.Annotations[edgev1.AnnotationVersion] = reported })
	c.want(2, "cannot change containerd and runc", with("a", "--containerd", "2.3.8")...)
	c.want(0, "", basic...)
	c.edit(func(n *corev1.Node) {
		v := versions("v1.34.2", "0.9.0")
		v.Containerd, v.Runc = "host", "host"
		nodes.SetAnnotation(n, edgev1.AnnotationVersion, nodes.Encode(v))
	})
	c.want(2, "no sum for runc-1.5.4-linux-amd64", with("b", "--runc", "1.5.4")...)
	c.want(0, "", with("c", "--containerd", "2.3.8")...)
	has("2.3.8", "host")
	if !strings.Contains(c.calls(), "drain") {
		t.Errorf("no drain:\n%s", c.calls())
	}
	c.want(0, "", with("d", "--runc", "1.5.3")...)
	has("2.3.8", "1.5.3")

	c.want(0, "", with("e")...) // names neither
	has("2.3.8", "1.5.3")
	if strings.Contains(c.calls(), "drain") {
		t.Errorf("drained for nothing:\n%s", c.calls())
	}

	c.becomes("fails", "")
	c.want(3, "RolledBack", with("f", "--containerd", "2.3.9")...)
	has("2.3.8", "1.5.3")
	if back, _ := decode[edgev1.Target](c.node(), edgev1.AnnotationTargetVersion); back.Upgrade != "" || back.Containerd != "2.3.8" || back.Runc != "1.5.3" {
		t.Errorf("the target is %+v", back)
	}
	c.becomes("", "")
	c.want(0, "", with("g", "--containerd", "host", "--runc", "host")...)
	has("host", "host")
}

// TestMayNotList: without a right that a run needs, it does not wait for its time to be over.
func TestMayNotList(t *testing.T) {
	t.Parallel()
	c := newUpgrade(t)
	c.api.Change(func() {
		c.api.Authorize = func(r apitest.Request) bool { return r.Resource != "jobs" }
	})
	c.want(1, "cannot list the Jobs", full...)
	c.untouched()
}

// TestTakenOver: of two runs the older one ends, and leaves the Node to the other.
func TestTakenOver(t *testing.T) {
	t.Parallel()
	c := newUpgrade(t)
	c.becomes("sleeps", "")
	c.once(c.hasTarget, func() {
		c.edit(func(n *corev1.Node) { n.Annotations["2you.io/upgrade-cordon"] = "other" })
	})
	c.want(4, "another run has taken over: other", full...)
	if !c.node().Spec.Unschedulable {
		t.Error("it was uncordoned")
	}
}

// TestStoppedAnywhere stops a run at each call of kubectl, and then runs it again.
func TestStoppedAnywhere(t *testing.T) {
	c := newUpgrade(t)
	c.want(0, "", full...)
	n := strings.Count(c.calls(), "\n")
	if n < 15 {
		t.Fatalf("%d calls", n)
	}
	for i := 1; i <= n; i++ {
		for _, how := range []string{"TERM before", "TERM after", "KILL before", "KILL after"} {
			t.Run(fmt.Sprintf("%s %d", how, i), func(t *testing.T) {
				t.Parallel()
				c := newUpgrade(t)
				c.write("stop", fmt.Sprintf("%d %s\n", i, how))
				code := c.run(full...)
				if strings.HasPrefix(how, "TERM") {
					if code != 0 && code != 4 {
						t.Errorf("exit code %d\n%s", code, c.log)
					}
					if now := c.node(); now.Spec.Unschedulable || len(now.Spec.Taints) != 2 {
						t.Errorf("a cordon or the taint is left:\n%s", c.log)
					}
				}
				_ = os.Remove(filepath.Join(c.dir, "stop"))
				id := "run/1"
				if i%2 == 0 {
					id = "2"
				}
				c.want(0, "", append(slices.Clone(full), "--id", id)...)
				c.upgraded()
				if c.node().Labels[edgev1.LabelHostStep] != "r1" {
					t.Error("no host step")
				}
			})
		}
	}
}

// decode reads a JSON annotation; ok is false when it is missing or malformed.
func decode[T any](n *corev1.Node, key string) (v T, ok bool) {
	return v, json.Unmarshal([]byte(n.Annotations[key]), &v) == nil
}
