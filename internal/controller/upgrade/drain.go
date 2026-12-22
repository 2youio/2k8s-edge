package upgrade

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// podNodeField is the Pod field selector for the pods of a node.
const podNodeField = "spec.nodeName"

func (x *run) podsOn(ctx context.Context, node string) ([]*corev1.Pod, error) {
	var pods corev1.PodList
	if err := x.r.Pods.List(ctx, &pods, client.MatchingFields{podNodeField: node}); err != nil {
		return nil, fmt.Errorf("pods of node %s: %w", node, err)
	}
	out := make([]*corev1.Pod, len(pods.Items))
	for i := range pods.Items {
		out[i] = &pods.Items[i]
	}
	return out, nil
}

// evict asks once for each pod to leave. A refusal, such as a PodDisruptionBudget's, is
// tried again on the next pass until the drain timeout. It returns an error of another kind.
func (x *run) evict(ctx context.Context, pods []*corev1.Pod) error {
	var failed error
	for _, p := range pods {
		if p.DeletionTimestamp != nil {
			continue
		}
		err := x.r.Client.SubResource("eviction").Create(ctx, p, &policyv1.Eviction{
			ObjectMeta: metav1.ObjectMeta{Name: p.Name, Namespace: p.Namespace}})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsTooManyRequests(err) {
			failed = cmp.Or(failed, fmt.Errorf("eviction of pod %s/%s: %w", p.Namespace, p.Name, err))
		}
	}
	return failed
}

// unowned returns the reason a drain must not start: a pod that no controller owns would
// be lost. It returns "" when there is none.
func unowned(pods []*corev1.Pod) string {
	for _, p := range pods {
		if !skipDrain(p) && metav1.GetControllerOf(p) == nil {
			return fmt.Sprintf("drain: pod %s/%s has no controller", p.Namespace, p.Name)
		}
	}
	return ""
}

// evictable returns the pods a drain evicts: not DaemonSet, mirror or finished pods.
func evictable(pods []*corev1.Pod) []*corev1.Pod {
	return slices.DeleteFunc(slices.Clone(pods), func(p *corev1.Pod) bool { return skipDrain(p) || daemonSetOf(p) != "" })
}

// daemonSetOf returns <namespace>/<name> of a pod's DaemonSet, or "".
func daemonSetOf(p *corev1.Pod) string {
	if c := metav1.GetControllerOf(p); c != nil && c.Kind == "DaemonSet" {
		return p.Namespace + "/" + c.Name
	}
	return ""
}

func isMirror(p *corev1.Pod) bool {
	_, ok := p.Annotations[corev1.MirrorPodAnnotationKey]
	return ok
}

func skipDrain(p *corev1.Pod) bool {
	return isMirror(p) || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
}

func podsLeft(step string, pods []*corev1.Pod, timeout time.Duration) string {
	return fmt.Sprintf("%s: pods left after %s: %s", step, timeout, podNames(pods))
}

func podNames(pods []*corev1.Pod) string {
	names := make([]string, len(pods))
	for i, p := range pods {
		names[i] = p.Namespace + "/" + p.Name
	}
	return strings.Join(names, ", ")
}
