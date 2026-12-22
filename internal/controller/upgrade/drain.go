package upgrade

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// podNodeField is the Pod field selector for the pods of a node.
const podNodeField = "spec.nodeName"

func (x *run) podsOn(ctx context.Context, node string) ([]corev1.Pod, error) {
	var pods corev1.PodList
	if err := x.r.Pods.List(ctx, &pods, client.MatchingFields{podNodeField: node}); err != nil {
		return nil, fmt.Errorf("pods of node %s: %w", node, err)
	}
	return pods.Items, nil
}

// evict asks once for each pod to leave. A refusal, such as a PodDisruptionBudget's, is
// tried again on the next pass until the drain timeout.
func (x *run) evict(ctx context.Context, pods []*corev1.Pod) {
	for _, p := range pods {
		if p.DeletionTimestamp != nil {
			continue
		}
		err := x.r.Client.SubResource("eviction").Create(ctx, p, &policyv1.Eviction{
			ObjectMeta: metav1.ObjectMeta{Name: p.Name, Namespace: p.Namespace}})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsTooManyRequests(err) {
			log.FromContext(ctx).Info("eviction failed", "pod", client.ObjectKeyFromObject(p), "err", err)
		}
	}
}

// unowned returns the reason a drain must not start: a pod that no controller owns would
// be lost. It returns "" when there is none.
func unowned(pods []corev1.Pod) string {
	for i := range pods {
		if p := &pods[i]; !skipDrain(p) && metav1.GetControllerOf(p) == nil {
			return fmt.Sprintf("drain: pod %s/%s has no controller", p.Namespace, p.Name)
		}
	}
	return ""
}

// evictable returns the pods a drain evicts: not DaemonSet, mirror or finished pods.
func evictable(pods []corev1.Pod) []*corev1.Pod {
	var out []*corev1.Pod
	for i := range pods {
		p := &pods[i]
		if c := metav1.GetControllerOf(p); skipDrain(p) || (c != nil && c.Kind == "DaemonSet") {
			continue
		}
		out = append(out, p)
	}
	return out
}

func skipDrain(p *corev1.Pod) bool {
	_, mirror := p.Annotations[corev1.MirrorPodAnnotationKey]
	return mirror || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
}

func podsLeft(pods []*corev1.Pod, timeout time.Duration) string {
	names := make([]string, len(pods))
	for i, p := range pods {
		names[i] = p.Namespace + "/" + p.Name
	}
	return fmt.Sprintf("drain: pods left after %s: %s", timeout, strings.Join(names, ", "))
}
