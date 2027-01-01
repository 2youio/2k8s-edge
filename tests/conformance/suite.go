package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/2youio/2k8s-edge/tests/internal/target"
)

const (
	suitePod       = "suite"
	suiteContainer = "suite"
	toolsContainer = "tools"
	resultsDir     = "/tmp/results"
	junitFile      = "junit_01.xml"
	logFile        = "e2e.log"

	// annotationLongest is on the run's namespace: how long after it was made tests may still run.
	annotationLongest = "conformance.2you.io/longest"

	// margin is what the suite gets beyond its limit to end by itself and to have its results read.
	margin = 30 * time.Minute
)

func namespaceOf(id string) string { return "conformance-" + id }

// setUp makes the run's namespace, by which a clean-up finds it, and the suite's rights.
func (c *cluster) setUp(ctx context.Context, id string, limit time.Duration) (*corev1.Namespace, error) {
	name := namespaceOf(id)
	ns, err := c.Kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name,
		Labels:      map[string]string{target.KeyRun: id, "pod-security.kubernetes.io/enforce": "privileged"},
		Annotations: map[string]string{annotationLongest: (limit + 2*margin).String()}}}, metav1.CreateOptions{})
	if apierrors.IsForbidden(err) {
		return nil, fmt.Errorf("%w: %w", errUnchanged, err)
	}
	if err != nil {
		return nil, err
	}
	if _, err = c.Kube.CoreV1().ServiceAccounts(name).Create(ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: suitePod}}, metav1.CreateOptions{}); err != nil {
		return ns, err
	}
	_, err = c.Kube.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{target.KeyRun: id}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: name, Name: suitePod}},
	}, metav1.CreateOptions{})
	return ns, err
}

// suiteArgs are the arguments of e2e.test. It waits for nodes to be ready before the tests and
// in some: the nodes that are not under test must not hold it up, now or later. Tests that need
// several nodes leave themselves out unless they are told the number.
func suiteArgs(p *target.Plan, extra []string) string {
	return strings.Join(append([]string{"--non-blocking-taints=" + target.KeyRun,
		"--allowed-not-ready-nodes=" + strconv.Itoa(len(p.Others)), "--num-nodes=" + strconv.Itoa(len(p.Targets))}, extra...), " ")
}

func suiteManifest(id string, p *target.Plan, o options, suiteImage string) *corev1.Pod {
	var terms []corev1.NodeSelectorTerm
	for _, n := range p.Runners {
		terms = append(terms, corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{
			{Key: metav1.ObjectNameField, Operator: corev1.NodeSelectorOpIn, Values: []string{n}}}})
	}
	results := []corev1.VolumeMount{{Name: "results", MountPath: resultsDir}}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: suitePod, Namespace: namespaceOf(id), Labels: map[string]string{target.KeyRun: id}},
		Spec: corev1.PodSpec{
			ServiceAccountName:    suitePod,
			RestartPolicy:         corev1.RestartPolicyNever,
			ActiveDeadlineSeconds: ptr.To(int64((o.profile.limit + margin).Seconds())),
			ShareProcessNamespace: ptr.To(true), // for pkill
			Tolerations:           []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: terms}}},
			Volumes: []corev1.Volume{{Name: "results", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
			Containers: []corev1.Container{
				{Name: suiteContainer, Image: suiteImage, VolumeMounts: results, Env: []corev1.EnvVar{
					{Name: "E2E_FOCUS", Value: o.profile.focus},
					{Name: "E2E_SKIP", Value: o.profile.skip},
					{Name: "E2E_EXTRA_GINKGO_ARGS", Value: fmt.Sprintf("--timeout=%s --procs=%d", o.profile.limit, o.profile.procs)},
					{Name: "E2E_EXTRA_ARGS", Value: suiteArgs(p, o.e2eArgs)},
					{Name: "RESULTS_DIR", Value: resultsDir},
				}},
				// Outlives the suite, for its results to be read.
				{Name: toolsContainer, Image: o.toolsImage, VolumeMounts: results, Command: []string{"sleep", "2147483"}},
			},
		},
	}
}

// watchSuite follows the suite's pod until the suite has ended. tick is called on each look, and may end it.
func (c *cluster) watchSuite(ctx context.Context, ns string, tick func() error) error {
	created, answered, logged := time.Now(), time.Now(), time.Now()
	return target.Every(ctx, c.poll, func() (bool, error) {
		pod, err := c.Kube.CoreV1().Pods(ns).Get(ctx, suitePod, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			return false, errors.New("the suite's pod is gone")
		case err != nil:
			// The operator's own line may be slow or down for a while.
			if time.Since(answered) > c.lost {
				return false, err
			}
			return false, nil
		}
		answered = time.Now()
		if err = tick(); err != nil {
			return false, err
		}
		running := false
		for _, s := range pod.Status.ContainerStatuses {
			if s.Name == suiteContainer && s.State.Terminated != nil {
				return true, nil
			}
			running = running || s.Name == suiteContainer && s.State.Running != nil
		}
		if pod.Status.Phase == corev1.PodFailed || pod.DeletionTimestamp != nil {
			return false, fmt.Errorf("the suite's pod was stopped: %s %s", pod.Status.Reason, pod.Status.Message)
		}
		if !running && time.Since(created) > c.start {
			return false, fmt.Errorf("the suite has not started after %s: %s", c.start, waitingFor(pod))
		}
		if time.Since(logged) > 5*time.Minute {
			logged = time.Now()
			c.Log.Printf("the tests are running, %s so far", time.Since(created).Round(time.Minute))
		}
		return false, nil
	})
}

func waitingFor(pod *corev1.Pod) string {
	var why []string
	for _, s := range pod.Status.ContainerStatuses {
		if w := s.State.Waiting; w != nil {
			why = append(why, strings.TrimSpace(s.Name+": "+w.Reason+" "+w.Message))
		}
	}
	for _, s := range pod.Status.Conditions {
		if s.Type == corev1.PodScheduled && s.Status != corev1.ConditionTrue {
			why = append(why, s.Reason+" "+s.Message)
		}
	}
	return strings.Join(why, "; ")
}

// interrupt asks ginkgo to stop its tests, clean up after them and write the results it has, and
// waits for that.
func (c *cluster) interrupt(ctx context.Context, ns string) {
	ctx, cancel := context.WithTimeoutCause(ctx, c.stop, errors.New("the tests did not stop in time"))
	defer cancel()
	err := c.exec(ctx, ns, []string{"pkill", "-INT", "-x", "ginkgo"}, io.Discard)
	if err == nil {
		err = c.watchSuite(ctx, ns, func() error { return nil })
	}
	if err != nil {
		c.Log.Printf("stop the tests: %v", err)
	}
}

// saveResults copies the suite's results into dir. A suite that was cut short may have only the log.
func (c *cluster) saveResults(ctx context.Context, ns, dir string) error {
	var errs []error
	for _, name := range []string{junitFile, logFile} { // the report needs only the first
		var err error
		for range 3 {
			if err = c.saveFile(ctx, ns, dir, name); err == nil || ctx.Err() != nil {
				break
			}
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (c *cluster) saveFile(ctx context.Context, ns, dir, name string) error {
	f, err := os.CreateTemp(dir, name+".part-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = c.fetch(ctx, ns, resultsDir+"/"+name, f)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, name))
}
