package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/2youio/2k8s-edge/tests/internal/target"
)

// work is what a workload of any kind shows.
type work struct {
	ref
	selector *metav1.LabelSelector
	// current: its controller has seen the last change, and all pods are of it.
	current     bool
	want, ready int32
}

func (w *work) done() bool { return w.current && w.ready >= w.want }

func (c *cluster) workload(ctx context.Context, r ref) (*work, error) {
	apps := c.Kube.AppsV1()
	switch r.kind {
	case "deploy":
		d, err := apps.Deployments(r.namespace).Get(ctx, r.name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		want := ptr.Deref(d.Spec.Replicas, 1)
		return &work{r, d.Spec.Selector, d.Status.ObservedGeneration >= d.Generation && d.Status.UpdatedReplicas >= want && d.Status.Replicas == d.Status.UpdatedReplicas,
			want, d.Status.ReadyReplicas}, nil
	case "sts":
		s, err := apps.StatefulSets(r.namespace).Get(ctx, r.name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		return &work{r, s.Spec.Selector, s.Status.ObservedGeneration >= s.Generation, ptr.Deref(s.Spec.Replicas, 1), s.Status.ReadyReplicas}, nil
	}
	d, err := apps.DaemonSets(r.namespace).Get(ctx, r.name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return &work{r, d.Spec.Selector, d.Status.ObservedGeneration >= d.Generation, d.Status.DesiredNumberScheduled, d.Status.NumberReady}, nil
}

// all lists the workloads of a namespace.
func (c *cluster) all(ctx context.Context, namespace string) ([]ref, error) {
	apps := c.Kube.AppsV1()
	var out []ref
	deploys, err := apps.Deployments(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for _, d := range deploys.Items {
		out = append(out, ref{namespace, "deploy", d.Name})
	}
	sets, err := apps.StatefulSets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for _, s := range sets.Items {
		out = append(out, ref{namespace, "sts", s.Name})
	}
	daemons, err := apps.DaemonSets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for _, d := range daemons.Items {
		out = append(out, ref{namespace, "ds", d.Name})
	}
	return out, nil
}

// unready fails if workloads are not ready, of these and, if so asked, all in the app's namespace. Pods with a UID of old
// do not count: the status of a workload may still be that of before they were deleted, so its pods are looked at too.
func (c *cluster) unready(ctx context.Context, a *app, names []string, others bool, old map[types.UID]bool) error {
	var refs []ref
	for _, n := range names {
		refs = append(refs, a.ref(n))
	}
	if others {
		more, err := c.all(ctx, a.Namespace)
		if err != nil {
			return err
		}
		refs = append(refs, more...)
	}
	var out []string
	for _, r := range refs {
		w, err := c.workload(ctx, r)
		switch {
		case apierrors.IsNotFound(err):
			out = append(out, r.String()+" is not there")
		case err != nil:
			return err
		case !w.done():
			out = append(out, fmt.Sprintf("%s has %d of %d ready", r, w.ready, w.want))
		default:
			pods, err := c.podsOfWork(ctx, w)
			if err != nil {
				return err
			}
			pods = slices.DeleteFunc(pods, func(p corev1.Pod) bool { return old[p.UID] || !target.PodReady(&p) })
			if len(pods) < int(w.want) {
				out = append(out, fmt.Sprintf("%s has %d of %d pods", r, len(pods), w.want))
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return errors.New(strings.Join(slices.Compact(out), "; "))
}

// waitReady waits for the app, and says what it lacks if that takes too long.
func (c *cluster) waitReady(ctx context.Context, a *app, names []string, others bool, old map[types.UID]bool) error {
	if err := c.Until(ctx, c.ready, "the app is not ready", func() error { return c.unready(ctx, a, names, others, old) }); err != nil {
		return fmt.Errorf("%w%s", err, c.whyNot(ctx, a))
	}
	return nil
}

// whyNot says what holds up the app's pods.
func (c *cluster) whyNot(ctx context.Context, a *app) string {
	l, err := c.Kube.CoreV1().Pods(a.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return ""
	}
	var out []string
	for _, p := range l.Items {
		for _, s := range slices.Concat(p.Status.InitContainerStatuses, p.Status.ContainerStatuses) {
			if w := s.State.Waiting; w != nil {
				out = append(out, fmt.Sprintf("%s/%s: %s %s", p.Name, s.Name, w.Reason, w.Message))
			}
		}
		for _, k := range p.Status.Conditions {
			if k.Type == corev1.PodScheduled && k.Status != corev1.ConditionTrue {
				out = append(out, fmt.Sprintf("%s: %s", p.Name, k.Message))
			}
		}
	}
	if len(out) == 0 {
		return ""
	}
	return "; pods: " + strings.Join(out, "; ")
}

// podsOf returns the running pods of workloads.
func (c *cluster) podsOf(ctx context.Context, a *app, names []string) ([]corev1.Pod, error) {
	var out []corev1.Pod
	for _, n := range names {
		w, err := c.workload(ctx, a.ref(n))
		if err != nil {
			return nil, err
		}
		pods, err := c.podsOfWork(ctx, w)
		if err != nil {
			return nil, err
		}
		if len(pods) == 0 {
			return nil, fmt.Errorf("%s has no pods", n)
		}
		out = append(out, pods...)
	}
	return out, nil
}

func (c *cluster) podsOfWork(ctx context.Context, w *work) ([]corev1.Pod, error) {
	s, err := metav1.LabelSelectorAsSelector(w.selector)
	if err != nil {
		return nil, err
	}
	return c.pods(ctx, w.namespace, s)
}

// pods lists the running pods of a namespace.
func (c *cluster) pods(ctx context.Context, namespace string, s labels.Selector) ([]corev1.Pod, error) {
	l, err := c.Kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: s.String()})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(l.Items, func(p corev1.Pod) bool {
		return p.Status.Phase != corev1.PodRunning || p.DeletionTimestamp != nil
	}), nil
}

// defaultClass reports whether the cluster makes volumes by itself.
func (c *cluster) defaultClass(ctx context.Context) (bool, error) {
	l, err := c.Kube.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err
	}
	for _, s := range l.Items {
		if s.Annotations["storageclass.kubernetes.io/is-default-class"] == "true" {
			return true, nil
		}
	}
	return false, nil
}

// needs are what an app may need of a cluster, and how to know that it is there: nil if only the caller knows.
var needs = map[string]func(*cluster, context.Context) (bool, error){
	"volumes":        (*cluster).defaultClass,
	"network-policy": nil,
	"device":         nil,
	"block-device":   nil,
}

// lacks names the needs that the cluster does not meet. -has names those the caller says it has.
func (c *cluster) lacks(ctx context.Context, a *app, o options, targets []corev1.Node) ([]string, error) {
	var out []string
	for _, n := range a.Needs {
		ok := slices.Contains(o.has, n)
		if f := needs[n]; !ok && f != nil {
			var err error
			if ok, err = f(c, ctx); err != nil {
				return nil, err
			}
		}
		if !ok {
			out = append(out, n)
		}
	}
	if len(a.nodeImages()) > 0 && o.link == "" {
		out = append(out, "a way to load its images onto the nodes: no -link")
	}
	if len(targets) < a.Nodes {
		out = append(out, fmt.Sprintf("%d nodes, there are %d", a.Nodes, len(targets)))
	}
	return out, nil
}
