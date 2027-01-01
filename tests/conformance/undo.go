package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/2youio/2k8s-edge/tests/internal/target"
)

// undoTimeout is for a whole clean-up.
const undoTimeout = 20 * time.Minute

// labelE2ERun is on every namespace the tests make. Its value differs by ginkgo process.
const labelE2ERun = "e2e-run"

func isTests(ns *corev1.Namespace) bool { return ns.Labels[labelE2ERun] != "" }

// undo takes back all a run did. It goes on after an error; the run's namespace stays until all
// is done, as it is what a later clean-up finds the run by. It returns the platform pods it moved.
func (c *cluster) undo(ctx context.Context, id string) (moved []string, err error) {
	runNS, err := c.Kube.CoreV1().Namespaces().Get(ctx, namespaceOf(id), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		c.Log.Printf("namespace %s is gone: what the tests of the run left is not looked for", namespaceOf(id))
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
		if err = c.DeleteReferences(ctx, tests, runNS.CreationTimestamp); err != nil {
			errs = append(errs, err)
		} else {
			// Only now: they are what the references are found by.
			for _, ns := range tests {
				errs = append(errs, client.IgnoreNotFound(c.Kube.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{})))
			}
			deleted = tests
		}
	}
	moved, err = c.Restore(ctx, id, append(tests, namespaceOf(id)))
	errs = append(errs, err)
	errs = append(errs, client.IgnoreNotFound(c.Kube.RbacV1().ClusterRoleBindings().Delete(ctx, namespaceOf(id), metav1.DeleteOptions{})))
	if runNS != nil {
		errs = append(errs, c.WaitGone(ctx, deleted))
		c.warnLeftovers(ctx, runNS.CreationTimestamp)
	}
	if err = errors.Join(errs...); err != nil || runNS == nil {
		return moved, err
	}
	if err = client.IgnoreNotFound(c.Kube.CoreV1().Namespaces().Delete(ctx, runNS.Name, metav1.DeleteOptions{})); err != nil {
		return moved, err
	}
	return moved, c.WaitGone(ctx, []string{runNS.Name})
}

func (c *cluster) stopSuite(ctx context.Context, ns string) error {
	pods := c.Kube.CoreV1().Pods(ns)
	now := int64(0)
	if err := client.IgnoreNotFound(pods.Delete(ctx, suitePod, metav1.DeleteOptions{GracePeriodSeconds: &now})); err != nil {
		return err
	}
	return c.Within(ctx, c.Gone, "stop the suite", func() (bool, error) {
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
	l, err := c.Kube.CoreV1().Namespaces().List(ctx, metav1.ListOptions{LabelSelector: labelE2ERun})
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

// warnLeftovers names objects made during the run that nothing ties to it for sure.
func (c *cluster) warnLeftovers(ctx context.Context, since metav1.Time) {
	for _, r := range []schema.GroupVersionResource{
		target.CRDs,
		schedulingv1.SchemeGroupVersion.WithResource("priorityclasses"),
		corev1.SchemeGroupVersion.WithResource("nodes"),
	} {
		l, err := c.Dyn.Resource(r).List(ctx, metav1.ListOptions{})
		if err != nil {
			c.Log.Printf("list %s: %v", r.Resource, err)
			continue
		}
		for _, o := range l.Items {
			if made := o.GetCreationTimestamp(); !made.Before(&since) {
				c.Log.Printf("%s %s was made during the run and is left: delete it if a test made it", r.Resource, o.GetName())
			}
		}
	}
}

func (c *cluster) cleanUp(ctx context.Context, id string) error {
	return c.CleanUp(ctx, id, func(id string) bool { return !target.IsApp(id) }, c.undo)
}

// free refuses a cluster that another run or another e2e suite uses.
func (c *cluster) free(ctx context.Context) error {
	if err := c.Free(ctx); err != nil {
		return err
	}
	l, err := c.Kube.CoreV1().Namespaces().List(ctx, metav1.ListOptions{LabelSelector: labelE2ERun})
	if err != nil {
		return err
	}
	if len(l.Items) > 0 {
		return fmt.Errorf("namespace %s is of another Kubernetes e2e run: wait for it, or delete the namespaces with the label %s", l.Items[0].Name, labelE2ERun)
	}
	return nil
}
