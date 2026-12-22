// Package hoststep makes the Jobs that run the step of the cluster's owner on the hosts of edge
// nodes, see deploy/host-step.
package hoststep

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodejob"
)

// Namespace and Name are where the PodTemplate is.
const (
	Namespace = "2k8s-edge-host"
	Name      = "host-step"
)

const (
	// keyRevision is the label of the PodTemplate with its revision, and an annotation of the pod.
	keyRevision = "edge.2you.io/host-step"
	// The other annotations of the pod: the policy in deploy/host-step has the same.
	keyBuild    = "edge.2you.io/build"
	keyKubelet  = "edge.2you.io/kubelet-version"
	keyKubeAPI  = "edge.2you.io/kube-api-version"
	keyDeadline = "edge.2you.io/deadline"

	// labelNode names the node on its Job and pod.
	labelNode = "edge.2you.io/host-step-node"
)

// Jobs runs the step on nodes.
type Jobs struct {
	Client client.Client
	// Reader reads from the apiserver: 2k8s-hub may not list PodTemplates and Jobs there.
	Reader client.Reader
}

// invalid is what only a person can correct.
type invalid struct{ error }

// IsInvalid reports whether err says that the PodTemplate is missing, wrong or of another revision.
func IsInvalid(err error) bool {
	_, ok := errors.AsType[invalid](err)
	return ok
}

// Template reads the PodTemplate for the step of a revision. IsInvalid tells a mistake from a failed read.
func (j *Jobs) Template(ctx context.Context, revision string) (*corev1.PodTemplate, error) {
	const where = "PodTemplate " + Namespace + "/" + Name
	t := &corev1.PodTemplate{}
	err := j.Reader.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: Name}, t)
	switch {
	case apierrors.IsForbidden(err):
		return nil, invalid{fmt.Errorf("hostStep needs the rights of deploy/host-step: %w", err)}
	case apierrors.IsNotFound(err):
		return nil, invalid{errors.New(where + " does not exist")}
	case err != nil:
		return nil, err
	}
	if err := Check(t); err != nil {
		return nil, invalid{fmt.Errorf("%s: %w", where, err)}
	}
	if got := Revision(t); got != revision {
		return nil, invalid{fmt.Errorf("%s is of revision %s, not %s", where, got, revision)}
	}
	return t, nil
}

// Start makes the Job of an upgrade's step on a node. It can run again after an error.
func (j *Jobs) Start(ctx context.Context, t *corev1.PodTemplate, u *edgev1.EdgeNodeUpgrade, n *corev1.Node, now, deadline time.Time) error {
	return nodejob.Create(ctx, j.Client, j.Reader, Job(t, u, n, now, deadline))
}

// Result reads how far the Job of an upgrade's step on a node is.
func (j *Jobs) Result(ctx context.Context, u *edgev1.EdgeNodeUpgrade, n *corev1.Node) (nodejob.Result, error) {
	return nodejob.Read(ctx, j.Reader, key(u, n), client.MatchingLabels{labelNode: n.Name})
}

// Revision returns the revision of a PodTemplate, "" if it has none.
func Revision(t *corev1.PodTemplate) string { return t.Labels[keyRevision] }

// Check returns why a PodTemplate cannot be used. The policy in deploy/host-step refuses its pod too.
func Check(t *corev1.PodTemplate) error {
	p := &t.Template.Spec
	switch {
	case Revision(t) == "":
		return fmt.Errorf("the label %s with the revision is missing", keyRevision)
	case p.RestartPolicy != corev1.RestartPolicyNever:
		return errors.New("restartPolicy must be Never")
	case ptr.Deref(p.AutomountServiceAccountToken, true):
		return errors.New("automountServiceAccountToken must be false")
	case p.NodeSelector[edgev1.LabelEdgeAgent] != edgev1.EdgeAgent2k8sEdge:
		return fmt.Errorf("nodeSelector must have %s: %s", edgev1.LabelEdgeAgent, edgev1.EdgeAgent2k8sEdge)
	case p.NodeName != "" || p.Tolerations != nil || p.PriorityClassName != "" || p.ActiveDeadlineSeconds != nil:
		return errors.New("nodeName, tolerations, priorityClassName and activeDeadlineSeconds are 2k8s-hub's to set")
	case p.Priority != nil || p.PreemptionPolicy != nil || p.SchedulingGates != nil: // no pod would be made
		return errors.New("priority, preemptionPolicy and schedulingGates do not go with a pod that is pinned to its node")
	}
	return nil
}

// Job makes the Job of an upgrade's host step on a node, from a PodTemplate that Check has passed.
func Job(t *corev1.PodTemplate, u *edgev1.EdgeNodeUpgrade, n *corev1.Node, now, deadline time.Time) *batchv1.Job {
	pod := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{"app.kubernetes.io/name": "2k8s-edge-host-step", labelNode: n.Name},
			Annotations: map[string]string{
				keyBuild: u.Spec.Build, keyRevision: Revision(t), keyDeadline: strconv.FormatInt(deadline.Unix(), 10),
				keyKubelet: u.Spec.Versions.Kubelet, keyKubeAPI: u.Spec.Versions.KubeAPI,
			}},
		Spec: *t.Template.Spec.DeepCopy(),
	}
	pod.Spec.ActiveDeadlineSeconds = ptr.To(nodejob.SecondsUntil(deadline, now)) // the kubelet keeps to it offline too
	job := nodejob.New(key(u, n), u, n, now, deadline, pod)
	job.Spec.Parallelism, job.Spec.Completions = ptr.To[int32](1), ptr.To[int32](1)
	return job
}

func key(u *edgev1.EdgeNodeUpgrade, n *corev1.Node) client.ObjectKey {
	return client.ObjectKey{Namespace: Namespace, Name: nodejob.Name("host-step", u, n)}
}
