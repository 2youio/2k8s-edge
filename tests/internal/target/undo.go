package target

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var CRDs = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

// Referring are the kinds of objects outside the test namespaces that point into them. Left behind,
// a webhook or an API service without its server breaks requests of others, and the deletion of namespaces.
var Referring = []struct {
	schema.GroupVersionResource
	namespace string
}{
	{admissionv1.SchemeGroupVersion.WithResource("validatingwebhookconfigurations"), ""},
	{admissionv1.SchemeGroupVersion.WithResource("mutatingwebhookconfigurations"), ""},
	{schema.GroupVersionResource{Group: "apiregistration.k8s.io", Version: "v1", Resource: "apiservices"}, ""},
	{CRDs, ""},
	{rbacv1.SchemeGroupVersion.WithResource("clusterrolebindings"), ""},
	{rbacv1.SchemeGroupVersion.WithResource("rolebindings"), metav1.NamespaceSystem},
}

// DeleteReferences deletes objects made since the start of the run that point into its test namespaces.
func (c *Cluster) DeleteReferences(ctx context.Context, tests []string, since metav1.Time) error {
	if len(tests) == 0 {
		return nil
	}
	var errs []error
	for _, r := range Referring {
		res := c.Dyn.Resource(r.GroupVersionResource).Namespace(r.namespace)
		l, err := res.List(ctx, metav1.ListOptions{})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, o := range l.Items {
			name, made := o.GetName(), o.GetCreationTimestamp()
			delete(o.Object, "metadata") // its namespace is the object's own
			if made.Before(&since) || !PointsInto(o.Object, tests) {
				continue
			}
			if err := client.IgnoreNotFound(res.Delete(ctx, name, metav1.DeleteOptions{})); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// PointsInto reports whether a field called namespace, at any depth, names one of the namespaces.
func PointsInto(v any, namespaces []string) bool {
	switch v := v.(type) {
	case map[string]any:
		if ns, ok := v["namespace"].(string); ok && slices.Contains(namespaces, ns) {
			return true
		}
		return slices.ContainsFunc(slices.Collect(maps.Values(v)), func(v any) bool { return PointsInto(v, namespaces) })
	case []any:
		return slices.ContainsFunc(v, func(v any) bool { return PointsInto(v, namespaces) })
	}
	return false
}

// Restore puts the nodes and the paused Deployments back. namespaces are the run's own. It goes on after
// an error, and returns the platform pods it moved.
func (c *Cluster) Restore(ctx context.Context, id string, namespaces []string) (moved []string, err error) {
	var errs []error // may hold nils
	nodes, err := c.NodeList(ctx)
	errs = append(errs, err)
	before := map[string]*restore{}
	for _, n := range nodes {
		r, err := readRestore(&n, id)
		if r != nil {
			before[n.Name] = r
			errs = append(errs, client.IgnoreNotFound(c.dropResources(ctx, &n)))
		}
		errs = append(errs, err, client.IgnoreNotFound(c.ChangeNode(ctx, &n, func(n *corev1.Node) error { return putBack(n, id) })))
	}
	for node, r := range before {
		m, err := c.moveStrays(ctx, node, r, namespaces)
		moved = append(moved, m...)
		errs = append(errs, err)
	}
	paused, err := c.Kube.AppsV1().Deployments("").List(ctx, metav1.ListOptions{LabelSelector: KeyRun + "=" + id})
	errs = append(errs, err)
	if err == nil {
		for _, d := range paused.Items {
			errs = append(errs, c.resume(ctx, &d))
		}
	}
	return moved, errors.Join(errs...)
}

// moveStrays deletes the pods that came to a target node only because its taints were off. Their
// controllers make new ones where they belong; NoSchedule alone would let them stay.
func (c *Cluster) moveStrays(ctx context.Context, node string, r *restore, testNamespaces []string) ([]string, error) {
	l, err := c.Kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + node})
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
			slices.Contains(testNamespaces, p.Namespace) || Tolerates(&p.Spec, r.Taints) {
			continue
		}
		if err := client.IgnoreNotFound(c.Kube.CoreV1().Pods(p.Namespace).Delete(ctx, p.Name, metav1.DeleteOptions{})); err != nil {
			errs = append(errs, err)
			continue
		}
		moved = append(moved, p.Namespace+"/"+p.Name+" from "+node)
	}
	return moved, errors.Join(errs...)
}

// Tolerates reports whether a pod may be on a node with these taints.
func Tolerates(spec *corev1.PodSpec, taints []corev1.Taint) bool {
	return !slices.ContainsFunc(taints, func(t corev1.Taint) bool {
		return !slices.ContainsFunc(spec.Tolerations, func(tol corev1.Toleration) bool {
			return tol.ToleratesTaint(klog.Background(), &t, true)
		})
	})
}

func (c *Cluster) WaitGone(ctx context.Context, namespaces []string) error {
	var left []string
	err := c.Within(ctx, c.Gone, "delete namespaces", func() (bool, error) {
		left = nil
		for _, ns := range namespaces {
			_, err := c.Kube.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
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

// Runs lists the runs that left something on the cluster.
func (c *Cluster) Runs(ctx context.Context) ([]string, error) {
	found := map[string]bool{}
	for _, r := range []schema.GroupVersionResource{
		corev1.SchemeGroupVersion.WithResource("namespaces"),
		rbacv1.SchemeGroupVersion.WithResource("clusterrolebindings"),
		appsv1.SchemeGroupVersion.WithResource("deployments"),
	} {
		l, err := c.Dyn.Resource(r).List(ctx, metav1.ListOptions{LabelSelector: KeyRun})
		if err != nil {
			return nil, err
		}
		for _, o := range l.Items {
			found[o.GetLabels()[KeyRun]] = true
		}
	}
	nodes, err := c.NodeList(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		for _, t := range n.Spec.Taints {
			if t.Key == KeyRun {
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

// CleanUp undoes the run id, or "all", or says which there are. mine tells the runs of this runner from others'.
func (c *Cluster) CleanUp(ctx context.Context, id string, mine func(id string) bool, undo func(context.Context, string) ([]string, error)) error {
	runs, err := c.Runs(ctx)
	if err != nil {
		return err
	}
	all := len(runs)
	runs = slices.DeleteFunc(runs, func(id string) bool { return !mine(id) })
	if len(runs) < all {
		c.Log.Print("there are runs of another runner of tests/ too: its own clean-up undoes them")
	}
	switch {
	case len(runs) == 0:
		c.Log.Print("no run left anything here")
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
		c.Log.Printf("undoing the run %s", r)
		moved, err := undo(ctx, r)
		for _, m := range moved {
			c.Log.Printf("moved the pod %s", m)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("run %s: %w", r, err))
		}
	}
	return errors.Join(errs...)
}

// Free refuses a cluster that another run uses.
func (c *Cluster) Free(ctx context.Context) error {
	runs, err := c.Runs(ctx)
	if err != nil || len(runs) == 0 {
		return err
	}
	return fmt.Errorf("the run %s is still going or was killed; if killed, undo it first: %s clean-up %s -run %s",
		runs[0], Runner(runs[0]), c.Flags, runs[0])
}
