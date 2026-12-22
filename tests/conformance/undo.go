package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// undoTimeout is for a whole clean-up.
const undoTimeout = 20 * time.Minute

// labelE2ERun is on every namespace the tests make. Its value differs by ginkgo process.
const labelE2ERun = "e2e-run"

// undo takes back all a run did. It goes on after an error; the run's namespace stays until all
// is done, as it is what a later clean-up finds the run by. It returns the platform pods it moved.
func (c *cluster) undo(ctx context.Context, id string) (moved []string, err error) {
	runNS, err := c.kube.CoreV1().Namespaces().Get(ctx, namespaceOf(id), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		c.log.Printf("namespace %s is gone: what the tests of the run left is not looked for", namespaceOf(id))
		runNS = nil
	} else if err != nil {
		return nil, err
	}
	var errs []error // may hold nils
	var tests, deleted []string
	if runNS != nil {
		// First the suite, so that it makes nothing new.
		errs = append(errs, c.stopSuite(ctx, runNS.Name))
		tests, err = c.testNamespaces(ctx, runNS)
		errs = append(errs, err)
		if err = c.deleteReferences(ctx, tests, runNS.CreationTimestamp); err != nil {
			errs = append(errs, err)
		} else {
			// Only now: they are what the references are found by.
			for _, ns := range tests {
				errs = append(errs, client.IgnoreNotFound(c.kube.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{})))
			}
			deleted = tests
		}
	}
	nodes, err := c.nodeList(ctx)
	errs = append(errs, err)
	before := map[string]*restore{}
	for _, n := range nodes {
		r, err := readRestore(&n, id)
		if r != nil {
			before[n.Name] = r
			errs = append(errs, client.IgnoreNotFound(c.dropResources(ctx, &n)))
		}
		errs = append(errs, err, client.IgnoreNotFound(c.changeNode(ctx, &n, func(n *corev1.Node) error { return putBack(n, id) })))
	}
	for node, r := range before {
		m, err := c.moveStrays(ctx, node, r, append(tests, namespaceOf(id)))
		moved = append(moved, m...)
		errs = append(errs, err)
	}
	paused, err := c.kube.AppsV1().Deployments("").List(ctx, metav1.ListOptions{LabelSelector: keyRun + "=" + id})
	errs = append(errs, err)
	if err == nil {
		for _, d := range paused.Items {
			errs = append(errs, c.resume(ctx, &d))
		}
	}
	errs = append(errs, client.IgnoreNotFound(c.kube.RbacV1().ClusterRoleBindings().Delete(ctx, namespaceOf(id), metav1.DeleteOptions{})))
	if runNS != nil {
		errs = append(errs, c.waitGone(ctx, deleted))
		c.warnLeftovers(ctx, runNS.CreationTimestamp)
	}
	if err = errors.Join(errs...); err != nil || runNS == nil {
		return moved, err
	}
	if err = client.IgnoreNotFound(c.kube.CoreV1().Namespaces().Delete(ctx, runNS.Name, metav1.DeleteOptions{})); err != nil {
		return moved, err
	}
	return moved, c.waitGone(ctx, []string{runNS.Name})
}

func (c *cluster) stopSuite(ctx context.Context, ns string) error {
	pods := c.kube.CoreV1().Pods(ns)
	now := int64(0)
	if err := client.IgnoreNotFound(pods.Delete(ctx, suitePod, metav1.DeleteOptions{GracePeriodSeconds: &now})); err != nil {
		return err
	}
	return c.within(ctx, c.gone, "stop the suite", func() (bool, error) {
		_, err := pods.Get(ctx, suitePod, metav1.GetOptions{})
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	})
}

// testNamespaces lists the namespaces the run's tests made: those with the suite's label, made
// by the apiserver's clock while the run could last. No other suite may run then: see free.
func (c *cluster) testNamespaces(ctx context.Context, runNS *corev1.Namespace) ([]string, error) {
	longest, err := time.ParseDuration(runNS.Annotations[annotationLongest])
	if err != nil {
		return nil, fmt.Errorf("namespace %s: annotation %s: %w", runNS.Name, annotationLongest, err)
	}
	deadline := runNS.CreationTimestamp.Add(longest)
	l, err := c.kube.CoreV1().Namespaces().List(ctx, metav1.ListOptions{LabelSelector: labelE2ERun})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, ns := range l.Items {
		if made := ns.CreationTimestamp; !made.Before(&runNS.CreationTimestamp) && !made.After(deadline) {
			out = append(out, ns.Name)
		}
	}
	return out, nil
}

var crds = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

// referring are the kinds of objects outside the test namespaces that point into them. Left behind,
// a webhook or an API service without its server breaks requests of others, and the deletion of namespaces.
var referring = []struct {
	schema.GroupVersionResource
	namespace string
}{
	{admissionv1.SchemeGroupVersion.WithResource("validatingwebhookconfigurations"), ""},
	{admissionv1.SchemeGroupVersion.WithResource("mutatingwebhookconfigurations"), ""},
	{schema.GroupVersionResource{Group: "apiregistration.k8s.io", Version: "v1", Resource: "apiservices"}, ""},
	{crds, ""},
	{rbacv1.SchemeGroupVersion.WithResource("clusterrolebindings"), ""},
	{rbacv1.SchemeGroupVersion.WithResource("rolebindings"), metav1.NamespaceSystem},
}

// deleteReferences deletes objects made since the start of the run that point into its test namespaces.
func (c *cluster) deleteReferences(ctx context.Context, tests []string, since metav1.Time) error {
	if len(tests) == 0 {
		return nil
	}
	var errs []error
	for _, r := range referring {
		res := c.dyn.Resource(r.GroupVersionResource).Namespace(r.namespace)
		l, err := res.List(ctx, metav1.ListOptions{})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, o := range l.Items {
			name, made := o.GetName(), o.GetCreationTimestamp()
			delete(o.Object, "metadata") // its namespace is the object's own
			if made.Before(&since) || !pointsInto(o.Object, tests) {
				continue
			}
			if err := client.IgnoreNotFound(res.Delete(ctx, name, metav1.DeleteOptions{})); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// pointsInto reports whether a field called namespace, at any depth, names one of the namespaces.
func pointsInto(v any, namespaces []string) bool {
	switch v := v.(type) {
	case map[string]any:
		if ns, ok := v["namespace"].(string); ok && slices.Contains(namespaces, ns) {
			return true
		}
		return slices.ContainsFunc(slices.Collect(maps.Values(v)), func(v any) bool { return pointsInto(v, namespaces) })
	case []any:
		return slices.ContainsFunc(v, func(v any) bool { return pointsInto(v, namespaces) })
	}
	return false
}

// moveStrays deletes the pods that came to a target node only because its taints were off. Their
// controllers make new ones where they belong; NoSchedule alone would let them stay.
func (c *cluster) moveStrays(ctx context.Context, node string, r *restore, testNamespaces []string) ([]string, error) {
	l, err := c.kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + node})
	if err != nil {
		return nil, err
	}
	var moved []string
	var errs []error
	for _, p := range l.Items {
		owner := metav1.GetControllerOf(&p)
		came := p.CreationTimestamp
		if p.Status.StartTime != nil {
			came = *p.Status.StartTime // it may have been pending before the run
		}
		if came.Before(&r.Since) || owner == nil || owner.Kind == "Node" ||
			slices.Contains(testNamespaces, p.Namespace) || tolerates(&p.Spec, r.Taints) {
			continue
		}
		if err := client.IgnoreNotFound(c.kube.CoreV1().Pods(p.Namespace).Delete(ctx, p.Name, metav1.DeleteOptions{})); err != nil {
			errs = append(errs, err)
			continue
		}
		moved = append(moved, p.Namespace+"/"+p.Name+" from "+node)
	}
	return moved, errors.Join(errs...)
}

// tolerates reports whether a pod may be on a node with these taints.
func tolerates(spec *corev1.PodSpec, taints []corev1.Taint) bool {
	return !slices.ContainsFunc(taints, func(t corev1.Taint) bool {
		return !slices.ContainsFunc(spec.Tolerations, func(tol corev1.Toleration) bool {
			return tol.ToleratesTaint(klog.Background(), &t, true)
		})
	})
}

func (c *cluster) waitGone(ctx context.Context, namespaces []string) error {
	var left []string
	err := c.within(ctx, c.gone, "delete namespaces", func() (bool, error) {
		left = nil
		for _, ns := range namespaces {
			_, err := c.kube.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
			if client.IgnoreNotFound(err) != nil {
				return false, err
			}
			if err == nil {
				left = append(left, ns)
			}
		}
		return len(left) == 0, nil
	})
	if err != nil && len(left) > 0 {
		return fmt.Errorf("%w: %s", err, strings.Join(left, ", "))
	}
	return err
}

// warnLeftovers names objects made during the run that nothing ties to it for sure.
func (c *cluster) warnLeftovers(ctx context.Context, since metav1.Time) {
	for _, r := range []schema.GroupVersionResource{
		crds,
		schedulingv1.SchemeGroupVersion.WithResource("priorityclasses"),
		corev1.SchemeGroupVersion.WithResource("nodes"),
	} {
		l, err := c.dyn.Resource(r).List(ctx, metav1.ListOptions{})
		if err != nil {
			c.log.Printf("list %s: %v", r.Resource, err)
			continue
		}
		for _, o := range l.Items {
			if made := o.GetCreationTimestamp(); !made.Before(&since) {
				c.log.Printf("%s %s was made during the run and is left: delete it if a test made it", r.Resource, o.GetName())
			}
		}
	}
}

// runs lists the runs that left something on the cluster.
func (c *cluster) runs(ctx context.Context) ([]string, error) {
	found := map[string]bool{}
	for _, r := range []schema.GroupVersionResource{
		corev1.SchemeGroupVersion.WithResource("namespaces"),
		rbacv1.SchemeGroupVersion.WithResource("clusterrolebindings"),
		appsv1.SchemeGroupVersion.WithResource("deployments"),
	} {
		l, err := c.dyn.Resource(r).List(ctx, metav1.ListOptions{LabelSelector: keyRun})
		if err != nil {
			return nil, err
		}
		for _, o := range l.Items {
			found[o.GetLabels()[keyRun]] = true
		}
	}
	nodes, err := c.nodeList(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		for _, t := range n.Spec.Taints {
			if t.Key == keyRun {
				found[t.Value] = true
			}
		}
		r, err := parseRestore(&n)
		if err != nil {
			return nil, err
		}
		if r != nil {
			found[r.Run] = true
		}
	}
	return slices.Sorted(maps.Keys(found)), nil
}

func (c *cluster) cleanUp(ctx context.Context, id string) error {
	runs, err := c.runs(ctx)
	if err != nil {
		return err
	}
	switch {
	case len(runs) == 0:
		c.log.Print("no run left anything here")
		return nil
	case id == "":
		return fmt.Errorf("found the runs %s: undo one with -run ID or all with -run all; a run that is still going is stopped by it", strings.Join(runs, ", "))
	case id != "all" && !slices.Contains(runs, id):
		return fmt.Errorf("no run %s here, only %s", id, strings.Join(runs, ", "))
	case id != "all":
		runs = []string{id}
	}
	var errs []error
	for _, r := range runs {
		c.log.Printf("undoing the run %s", r)
		moved, err := c.undo(ctx, r)
		for _, m := range moved {
			c.log.Printf("moved the pod %s", m)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("run %s: %w", r, err))
		}
	}
	return errors.Join(errs...)
}

// free refuses a cluster that another run or another e2e suite uses.
func (c *cluster) free(ctx context.Context) error {
	runs, err := c.runs(ctx)
	if err != nil {
		return err
	}
	if len(runs) > 0 {
		return fmt.Errorf("the run %s is still going or was killed; if killed, undo it first: conformance clean-up %s -run %s",
			runs[0], c.flags, runs[0])
	}
	l, err := c.kube.CoreV1().Namespaces().List(ctx, metav1.ListOptions{LabelSelector: labelE2ERun})
	if err != nil {
		return err
	}
	if len(l.Items) > 0 {
		return fmt.Errorf("namespace %s is of another Kubernetes e2e run: wait for it, or delete the namespaces with the label %s", l.Items[0].Name, labelE2ERun)
	}
	return nil
}
