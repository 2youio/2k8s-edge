// Package nodejob runs a pod once on one node, as a Job of an EdgeNodeUpgrade.
package nodejob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

// ttl is how long a Job stays after its end.
const ttl = time.Hour

// Name is that of the Job of a kind that an upgrade has for a node, the same for each try.
func Name(kind string, u *edgev1.EdgeNodeUpgrade, n *corev1.Node) string {
	sum := sha256.Sum256([]byte(string(u.UID) + "/" + string(n.UID) + "/" + n.Name))
	return fmt.Sprintf("2k8s-edge-%s-%s", kind, hex.EncodeToString(sum[:8]))
}

// New makes a Job that runs a pod on a node, whatever its taints, until the deadline. The Job has the
// pod's labels, and goes with the upgrade.
func New(key client.ObjectKey, u *edgev1.EdgeNodeUpgrade, n *corev1.Node, now, deadline time.Time, pod corev1.PodTemplateSpec) *batchv1.Job {
	pod.Spec.NodeName = n.Name
	pod.Spec.PriorityClassName = "system-node-critical"
	pod.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: pod.Labels,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: edgev1.SchemeGroupVersion.String(), Kind: "EdgeNodeUpgrade", Name: u.Name, UID: u.UID}}},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To[int32](0), // each try is an EdgeNodeUpgrade of its own
			ActiveDeadlineSeconds:   ptr.To(SecondsUntil(deadline, now)),
			TTLSecondsAfterFinished: ptr.To(int32(ttl.Seconds())),
			Template:                pod,
		},
	}
}

// SecondsUntil is the time left until a deadline as Kubernetes takes it for a pod.
func SecondsUntil(deadline, now time.Time) int64 {
	return min(max(1, int64(deadline.Sub(now).Seconds())), math.MaxInt32)
}

// Create creates a Job, or reads the one that a try before has made.
func Create(ctx context.Context, c client.Client, reader client.Reader, job *batchv1.Job) error {
	err := c.Create(ctx, job)
	if apierrors.IsAlreadyExists(err) {
		err = reader.Get(ctx, client.ObjectKeyFromObject(job), job)
	}
	return err
}

// Result is how far a Job is.
type Result struct {
	// Found is false if there is no such Job, or none any more.
	Found bool
	// Active is true while the Job may still do something, Succeeded once its pod has succeeded.
	Active, Succeeded bool
	// Message is what a container that failed has left: its termination message, or the end of its log.
	Message string
	// Detail is why the pod does not run, or why the Job has ended; empty while it runs.
	Detail string
}

// Read reads how far a Job is; pods selects its pods, and may select those of others too.
func Read(ctx context.Context, c client.Reader, key client.ObjectKey, pods client.MatchingLabels) (Result, error) {
	var job batchv1.Job
	if err := c.Get(ctx, key, &job); err != nil {
		return Result{}, client.IgnoreNotFound(err)
	}
	r := Result{Found: true, Active: true}
	for _, cond := range job.Status.Conditions {
		if cond.Status == corev1.ConditionTrue && (cond.Type == batchv1.JobComplete || cond.Type == batchv1.JobFailed) {
			r.Active, r.Succeeded, r.Detail = false, cond.Type == batchv1.JobComplete, cond.Message
		}
	}
	if r.Succeeded || r.Active && ptr.Deref(job.Status.Ready, 0) > 0 {
		return r, nil
	}
	var list corev1.PodList
	if err := c.List(ctx, &list, client.InNamespace(key.Namespace), pods); err != nil {
		return Result{}, err
	}
	if r.Active {
		r.Detail = "its Job has no pod yet"
	}
	for i := range list.Items {
		if p := &list.Items[i]; metav1.IsControlledBy(p, &job) {
			r.look(p)
		}
	}
	return r, nil
}

// look adds what a pod of the Job tells.
func (r *Result) look(p *corev1.Pod) {
	all := slices.Concat(p.Status.InitContainerStatuses, p.Status.ContainerStatuses)
	switch {
	case !r.Active:
	case len(all) == 0:
		r.Detail = "the node has not started the pod " + p.Name + " of its Job"
	default:
		r.Detail = ""
	}
	if s := p.Status; s.Phase == corev1.PodFailed && s.Reason != "" { // by the kubelet, not a container
		r.Detail = strings.TrimSuffix(s.Reason+": "+s.Message, ": ")
	}
	for _, c := range all {
		switch st := c.State; {
		case st.Waiting != nil && st.Waiting.Reason != "PodInitializing": // an init container tells more
			r.Detail = strings.TrimSuffix(st.Waiting.Reason+": "+st.Waiting.Message, ": ")
		case st.Terminated != nil && st.Terminated.ExitCode != 0 && strings.TrimSpace(st.Terminated.Message) != "":
			r.Message = st.Terminated.Message
		}
	}
}

// LastLines returns the end of a log as one line.
func LastLines(log string) string {
	lines := strings.Split(strings.TrimSpace(log), "\n")
	return strings.Join(lines[max(0, len(lines)-3):], "; ")
}
