package target

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

const (
	// KeyRun is the label of all that a run makes, and the key of its taint. The value is the run's ID.
	KeyRun = "conformance.2you.io/run"
	// annotationRestore is on each target node: the JSON restore.
	annotationRestore = "conformance.2you.io/restore"
	// annotationReplicas is on each paused Deployment: its replicas before.
	annotationReplicas = "conformance.2you.io/replicas"
)

// restore is what a target node was like before the run.
type restore struct {
	Run    string             `json:"run"`
	Since  metav1.Time        `json:"since"`
	Taints []corev1.Taint     `json:"taints,omitempty"`
	Labels map[string]*string `json:"labels,omitempty"` // nil for a label the node did not have
}

func RunTaint(id string) corev1.Taint {
	return corev1.Taint{Key: KeyRun, Value: id, Effect: corev1.TaintEffectNoSchedule}
}

// api is what the typed clients of all kinds have.
type api[T client.Object] interface {
	Get(context.Context, string, metav1.GetOptions) (T, error)
	Patch(context.Context, string, types.PatchType, []byte, metav1.PatchOptions, ...string) (T, error)
}

// change patches an object that was read before, against the version that f saw.
func change[T client.Object](ctx context.Context, a api[T], obj T, f func(T) error) error {
	name, fresh := obj.GetName(), true
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() (err error) {
		if !fresh {
			if obj, err = a.Get(ctx, name, metav1.GetOptions{}); err != nil {
				return err
			}
		}
		fresh = false
		changed := obj.DeepCopyObject().(T)
		if err = f(changed); err != nil || equality.Semantic.DeepEqual(obj, changed) {
			return err
		}
		patch, err := client.MergeFromWithOptions(obj, client.MergeFromWithOptimisticLock{}).Data(changed)
		if err != nil {
			return err
		}
		_, err = a.Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
		return err
	})
	if err != nil {
		return fmt.Errorf("change %s: %w", name, err)
	}
	return nil
}

func (c *Cluster) ChangeNode(ctx context.Context, n *corev1.Node, f func(*corev1.Node) error) error {
	return change(ctx, c.Kube.CoreV1().Nodes(), n, f)
}

// openTarget lets the tests' pods onto a node, and notes on it what to put back.
func openTarget(n *corev1.Node, id string, since metav1.Time, o Selection) error {
	if n.Annotations[annotationRestore] != "" {
		return errors.New("another run has changed it")
	}
	if why := unusable(n, o.Lift); why != "" {
		return errors.New(why)
	}
	r := restore{Run: id, Since: since}
	n.Spec.Taints = slices.DeleteFunc(n.Spec.Taints, func(t corev1.Taint) bool {
		if !blocks(t) {
			return false
		}
		r.Taints = append(r.Taints, t)
		return true
	})
	if o.SiteLocal != "as-is" {
		r.Labels = map[string]*string{edgev1.AnnotationSiteLocal: nil}
		if v, ok := n.Labels[edgev1.AnnotationSiteLocal]; ok {
			r.Labels[edgev1.AnnotationSiteLocal] = &v
		}
		metav1.SetMetaDataLabel(&n.ObjectMeta, edgev1.AnnotationSiteLocal, strconv.FormatBool(o.SiteLocal == "on"))
	}
	metav1.SetMetaDataAnnotation(&n.ObjectMeta, annotationRestore, nodes.Encode(r))
	return nil
}

// closeNode keeps the tests' pods off a node, with a taint of the run's own: others may go away.
func (c *Cluster) closeNode(ctx context.Context, n *corev1.Node, id string) error {
	return c.ChangeNode(ctx, n, func(n *corev1.Node) error {
		if !HasTaint(n, RunTaint(id)) {
			n.Spec.Taints = append(n.Spec.Taints, RunTaint(id))
		}
		return nil
	})
}

func HasTaint(n *corev1.Node, t corev1.Taint) bool {
	return slices.ContainsFunc(n.Spec.Taints, func(h corev1.Taint) bool { return h.MatchTaint(&t) })
}

// parseRestore returns the note on a node, nil if there is none.
func parseRestore(n *corev1.Node) (*restore, error) {
	s := n.Annotations[annotationRestore]
	if s == "" {
		return nil, nil
	}
	var r restore
	if err := json.Unmarshal([]byte(s), &r); err != nil {
		return nil, fmt.Errorf("node %s: annotation %s: %w", n.Name, annotationRestore, err)
	}
	return &r, nil
}

// readRestore returns the note of one run.
func readRestore(n *corev1.Node, id string) (*restore, error) {
	r, err := parseRestore(n)
	if r != nil && r.Run != id {
		return nil, nil
	}
	return r, err
}

// suiteLeftover reports whether a taint or label key on a target node is one the tests put there.
func suiteLeftover(key string) bool { return strings.HasPrefix(key, "kubernetes.io/e2e-") }

// putBack undoes a run's changes of a node, and what killed tests left on it.
func putBack(n *corev1.Node, id string) error {
	n.Spec.Taints = slices.DeleteFunc(n.Spec.Taints, func(t corev1.Taint) bool { return t.Key == KeyRun && t.Value == id })
	r, err := readRestore(n, id)
	if err != nil || r == nil {
		return err
	}
	n.Spec.Taints = slices.DeleteFunc(n.Spec.Taints, func(t corev1.Taint) bool { return suiteLeftover(t.Key) })
	for _, t := range r.Taints {
		if !HasTaint(n, t) {
			n.Spec.Taints = append(n.Spec.Taints, t)
		}
	}
	for k := range n.Labels {
		if suiteLeftover(k) {
			delete(n.Labels, k)
		}
	}
	for k, v := range r.Labels {
		if v == nil {
			delete(n.Labels, k)
		} else {
			metav1.SetMetaDataLabel(&n.ObjectMeta, k, *v)
		}
	}
	delete(n.Annotations, annotationRestore)
	return nil
}

// SuiteResources are what the preemption tests add to the status of target nodes.
var SuiteResources = []corev1.ResourceName{"scheduling.k8s.io/foo", "example.com/fakecpu"}

// dropResources takes what killed tests left out of a node's status.
func (c *Cluster) dropResources(ctx context.Context, n *corev1.Node) error {
	gone := map[corev1.ResourceName]any{}
	for _, r := range SuiteResources {
		_, capacity := n.Status.Capacity[r]
		if _, allocatable := n.Status.Allocatable[r]; capacity || allocatable {
			gone[r] = nil
		}
	}
	if len(gone) == 0 {
		return nil
	}
	patch := nodes.Encode(map[string]any{"status": map[string]any{"capacity": gone, "allocatable": gone}})
	_, err := c.Kube.CoreV1().Nodes().Patch(ctx, n.Name, types.MergePatchType, []byte(patch), metav1.PatchOptions{}, "status")
	return err
}

// Place changes the nodes for the run, and waits until the target nodes stay open.
func (c *Cluster) Place(ctx context.Context, p *Plan, id string, since metav1.Time) error {
	for _, n := range p.Others {
		if err := c.closeNode(ctx, &n, id); err != nil {
			return err
		}
	}
	for _, n := range p.Targets {
		if err := c.ChangeNode(ctx, &n, func(n *corev1.Node) error { return openTarget(n, id, since, p.Selection) }); err != nil {
			return err
		}
	}
	end := time.Now().Add(c.Settle)
	return Every(ctx, c.Quick, func() (bool, error) {
		nodes, err := c.NodeList(ctx)
		if err != nil {
			return false, err
		}
		return time.Now().After(end), returned(nodes, id)
	})
}

var ErrClosed = errors.New("something puts the taints back that the run takes off")

// returned fails if taints that a run took off are there again: no test could go on.
func returned(nodes []corev1.Node, id string) error {
	var out []string
	for _, n := range nodes {
		r, err := readRestore(&n, id)
		if err != nil || r == nil {
			continue
		}
		for _, t := range r.Taints {
			if HasTaint(&n, t) {
				out = append(out, fmt.Sprintf("%s on %s", t.ToString(), n.Name))
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s; if it is a controller, stop it for the run with -pause namespace/deployment", ErrClosed, strings.Join(out, "; "))
}

// PauseAll scales the Deployments to zero and waits until their pods are gone.
func (c *Cluster) PauseAll(ctx context.Context, deployments []string, id string) error {
	for _, name := range deployments {
		d, err := c.deployment(ctx, name)
		if err != nil {
			return err
		}
		err = change(ctx, c.Kube.AppsV1().Deployments(d.Namespace), d, func(d *appsv1.Deployment) error {
			if d.Labels[KeyRun] != "" {
				return errors.New("a run has paused it already")
			}
			metav1.SetMetaDataAnnotation(&d.ObjectMeta, annotationReplicas, strconv.Itoa(int(ptr.Deref(d.Spec.Replicas, 1))))
			metav1.SetMetaDataLabel(&d.ObjectMeta, KeyRun, id)
			d.Spec.Replicas = new(int32)
			return nil
		})
		if err != nil {
			return err
		}
	}
	for _, name := range deployments {
		if err := c.Within(ctx, c.Gone, "stop "+name, func() (bool, error) {
			d, err := c.deployment(ctx, name)
			return err == nil && d.Status.ObservedGeneration >= d.Generation && d.Status.Replicas == 0, err
		}); err != nil {
			return err
		}
	}
	return nil
}

func (c *Cluster) deployment(ctx context.Context, name string) (*appsv1.Deployment, error) {
	ns, name, _ := strings.Cut(name, "/")
	return c.Kube.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
}

func (c *Cluster) resume(ctx context.Context, d *appsv1.Deployment) error {
	return change(ctx, c.Kube.AppsV1().Deployments(d.Namespace), d, func(d *appsv1.Deployment) error {
		n, err := strconv.ParseInt(d.Annotations[annotationReplicas], 10, 32)
		if err != nil {
			return fmt.Errorf("annotation %s: %w", annotationReplicas, err)
		}
		d.Spec.Replicas = ptr.To(int32(n))
		delete(d.Labels, KeyRun)
		delete(d.Annotations, annotationReplicas)
		return nil
	})
}

// KeepClosed keeps the tests off nodes that joined or lost their taint meanwhile. It fails if
// something has closed target nodes again.
func (c *Cluster) KeepClosed(ctx context.Context, seen *Observer, id string, targets []string) ([]string, error) {
	list, err := seen.Nodes.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	var notes []string
	var open []corev1.Node
	for _, n := range list {
		if slices.Contains(targets, n.Name) {
			open = append(open, *n)
			continue
		}
		// Tests make nodes of their own, cordoned ones.
		if HasTaint(n, RunTaint(id)) || n.Spec.Unschedulable {
			continue
		}
		if err := c.closeNode(ctx, n, id); err != nil {
			notes = append(notes, err.Error())
			continue
		}
		notes = append(notes, "node "+n.Name+" was open to the tests for a while")
	}
	return notes, returned(open, id)
}

// appPrefix tells the runs of tests/apps from those of tests/conformance.
const appPrefix = "app-"

// NewID returns the ID of a run.
func NewID(app bool) string {
	id := time.Now().UTC().Format("20060102-150405") + "-" + rand.String(4)
	if app {
		id = appPrefix + id
	}
	return id
}

// IsApp reports whether a run is one of tests/apps.
func IsApp(id string) bool { return strings.HasPrefix(id, appPrefix) }

// Runner names the command that made a run.
func Runner(id string) string {
	if IsApp(id) {
		return "apps"
	}
	return "conformance"
}
