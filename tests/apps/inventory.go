package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/2youio/2k8s-edge/tests/internal/target"
)

// inventory is the names of all cluster-wide objects, by resource.group.
type inventory map[string][]string

// comeAndGo are kinds that the cluster itself makes all the time, or that go with others.
var comeAndGo = []schema.GroupResource{
	{Resource: "nodes"}, {Resource: "namespaces"}, {Resource: "persistentvolumes"}, {Resource: "componentstatuses"},
	{Group: "storage.k8s.io", Resource: "csinodes"}, {Group: "storage.k8s.io", Resource: "volumeattachments"},
	{Group: "networking.k8s.io", Resource: "ipaddresses"},
	// Calico's API server shows one for each namespace and ServiceAccount, and refuses to delete it.
	{Group: "projectcalico.org", Resource: "profiles"},
}

// perPod are kinds in which Calico and Cilium keep what they have given to nodes and pods.
var perPod = []string{"blockaffinities", "ipamblocks", "ipamhandles", "caliconodestatuses", "ciliumendpointslices", "ciliumidentities", "ciliumnodes"}

// clusterWide lists the kinds of cluster-wide objects, but for those that come and go.
func (c *cluster) clusterWide() ([]schema.GroupVersionResource, error) {
	lists, err := c.Kube.Discovery().ServerPreferredResources()
	if err != nil && !discovery.IsGroupDiscoveryFailedError(err) { // an API of the app may not answer
		return nil, err
	}
	var out []schema.GroupVersionResource
	for _, l := range discovery.FilteredBy(discovery.SupportsAllVerbs{Verbs: []string{"list", "delete"}}, lists) {
		gv, err := schema.ParseGroupVersion(l.GroupVersion)
		if err != nil {
			return nil, err
		}
		for _, r := range l.APIResources {
			gvr := gv.WithResource(r.Name)
			if !r.Namespaced && !slices.Contains(comeAndGo, gvr.GroupResource()) && !slices.Contains(perPod, r.Name) {
				out = append(out, gvr)
			}
		}
	}
	return out, nil
}

// found is a cluster-wide object.
type found struct {
	schema.GroupVersionResource
	unstructured.Unstructured
}

func (f found) String() string { return f.GroupResource().String() + " " + f.GetName() }

// objects lists the cluster-wide objects that before does not have.
func (c *cluster) objects(ctx context.Context, before inventory) ([]found, error) {
	kinds, err := c.clusterWide()
	if err != nil {
		return nil, err
	}
	var out []found
	for _, r := range kinds {
		l, err := c.Dyn.Resource(r).List(ctx, metav1.ListOptions{})
		if apierrors.IsNotFound(err) || apierrors.IsMethodNotSupported(err) || apierrors.IsServiceUnavailable(err) {
			continue // its API has just gone
		}
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", r.GroupResource(), err)
		}
		for _, o := range l.Items {
			// The apiserver makes and deletes these itself, with the CRD.
			if o.GetLabels()["kube-aggregator.kubernetes.io/automanaged"] != "" {
				continue
			}
			if !slices.Contains(before[r.GroupResource().String()], o.GetName()) {
				out = append(out, found{r, o})
			}
		}
	}
	return out, nil
}

func (c *cluster) takeInventory(ctx context.Context) (inventory, error) {
	all, err := c.objects(ctx, nil)
	if err != nil {
		return nil, err
	}
	out := inventory{}
	for _, o := range all {
		k := o.GroupResource().String()
		out[k] = append(out[k], o.GetName())
	}
	l, err := c.Kube.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for _, ns := range l.Items {
		out["namespaces"] = append(out["namespaces"], ns.Name)
	}
	return out, nil
}

// namespaces are those of the app that the run made.
func (c *cluster) namespaces(ctx context.Context, a *app, before inventory) ([]string, error) {
	l, err := c.Kube.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, ns := range l.Items {
		if a.owns(ns.Name) && !slices.Contains(before["namespaces"], ns.Name) {
			out = append(out, ns.Name)
		}
	}
	return out, nil
}

// late reports whether an object was made after the app was installed, and points into none of its
// namespaces: then someone else may have made it.
func late(o *unstructured.Unstructured, installed time.Time, namespaces []string) bool {
	made := o.GetCreationTimestamp()
	if installed.IsZero() || !made.After(installed) {
		return false
	}
	content := maps.Clone(o.Object)
	delete(content, "metadata")
	return !target.PointsInto(content, namespaces)
}

const (
	groupCRDs = "customresourcedefinitions.apiextensions.k8s.io"
	// An object of these without its server stops requests of others.
	groupAPIs = "apiservices.apiregistration.k8s.io"
	// Kubelets make these all the time.
	requests = "certificatesigningrequests.certificates.k8s.io"
	webhooks = "webhookconfigurations.admissionregistration.k8s.io"
)

func calls(o found) bool {
	r := o.GroupResource().String()
	return r == groupAPIs || strings.HasSuffix(r, webhooks)
}

// sweep deletes what an app has left. It goes on after an error, and returns what it did not delete.
func (c *cluster) sweep(ctx context.Context, a *app, before inventory, installed time.Time, uninstall func() error) (left []string, err error) {
	var errs []error // may hold nils
	namespaces, err := c.namespaces(ctx, a, before)
	errs = append(errs, err)
	split := func() (mine []found, err error) {
		all, err := c.objects(ctx, before)
		if err != nil {
			return nil, err
		}
		left = nil
		for _, o := range all {
			named := matches(a.Objects, o.GetName())
			if o.GroupResource().String() == requests && !named {
				continue
			}
			if late(&o.Unstructured, installed, namespaces) && !named {
				left = append(left, o.String())
			} else {
				mine = append(mine, o)
			}
		}
		return mine, nil
	}
	look := func() []found {
		mine, err := split()
		errs = append(errs, err)
		return mine
	}
	// The custom resources first, while the operator is there to finish them.
	crds := slices.DeleteFunc(look(), func(o found) bool { return o.GroupResource().String() != groupCRDs })
	if err := c.deleteCustom(ctx, crds); err != nil {
		c.Log.Printf("the operator did not finish them, so their finalizers go: %v", err)
	}
	if err := uninstall(); err != nil {
		c.Log.Printf("uninstall: %v; deleting what it left", err)
	}
	for _, o := range look() {
		if calls(o) {
			errs = append(errs, c.delete(ctx, o))
		}
	}
	errs = append(errs, c.dropFinalizers(ctx, crds))
	for _, ns := range namespaces {
		errs = append(errs, client.IgnoreNotFound(c.Kube.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{})))
	}
	for _, o := range look() {
		errs = append(errs, c.delete(ctx, o))
	}
	errs = append(errs, c.WaitGone(ctx, namespaces))
	var mine []found
	errs = append(errs, c.Until(ctx, c.Gone, "delete the app's cluster-wide objects", func() (err error) {
		// A full look takes many requests: first those that were there the last time.
		mine = slices.DeleteFunc(mine, func(o found) bool {
			_, err := c.Dyn.Resource(o.GroupVersionResource).Get(ctx, o.GetName(), metav1.GetOptions{})
			return apierrors.IsNotFound(err)
		})
		if len(mine) == 0 {
			if mine, err = split(); err != nil {
				return err
			}
		}
		if len(mine) > 0 {
			return fmt.Errorf("%d are left, such as %s", len(mine), mine[0])
		}
		return nil
	}))
	return left, errors.Join(errs...)
}

func (c *cluster) delete(ctx context.Context, o found) error {
	background := metav1.DeletePropagationBackground
	return client.IgnoreNotFound(c.Dyn.Resource(o.GroupVersionResource).Delete(ctx, o.GetName(), metav1.DeleteOptions{PropagationPolicy: &background}))
}

// custom calls f for each object of the CRDs, and returns how many there are.
func (c *cluster) custom(ctx context.Context, crds []found, f func(schema.GroupVersionResource, *unstructured.Unstructured) error) (n int, err error) {
	var errs []error
	for _, crd := range crds {
		group, _, _ := unstructured.NestedString(crd.Object, "spec", "group")
		plural, _, _ := unstructured.NestedString(crd.Object, "spec", "names", "plural")
		versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
		for _, v := range versions {
			v, _ := v.(map[string]any)
			if v["served"] != true {
				continue
			}
			r := schema.GroupVersionResource{Group: group, Version: fmt.Sprint(v["name"]), Resource: plural}
			l, err := c.Dyn.Resource(r).List(ctx, metav1.ListOptions{})
			if client.IgnoreNotFound(err) != nil {
				errs = append(errs, err)
				continue
			}
			if l != nil {
				for i := range l.Items {
					n++
					errs = append(errs, client.IgnoreNotFound(f(r, &l.Items[i])))
				}
			}
			break // one version shows all objects
		}
	}
	return n, errors.Join(errs...)
}

func (c *cluster) deleteCustom(ctx context.Context, crds []found) error {
	return c.Until(ctx, c.finish, "delete the custom resources", func() error {
		n, err := c.custom(ctx, crds, func(r schema.GroupVersionResource, o *unstructured.Unstructured) error {
			if o.GetDeletionTimestamp() != nil {
				return nil
			}
			return c.Dyn.Resource(r).Namespace(o.GetNamespace()).Delete(ctx, o.GetName(), metav1.DeleteOptions{})
		})
		if n > 0 {
			err = errors.Join(err, fmt.Errorf("%d are left", n))
		}
		return err
	})
}

func (c *cluster) dropFinalizers(ctx context.Context, crds []found) error {
	_, err := c.custom(ctx, crds, func(r schema.GroupVersionResource, o *unstructured.Unstructured) error {
		if len(o.GetFinalizers()) == 0 {
			return nil
		}
		_, err := c.Dyn.Resource(r).Namespace(o.GetNamespace()).Patch(ctx, o.GetName(), types.MergePatchType,
			[]byte(`{"metadata":{"finalizers":null}}`), metav1.PatchOptions{})
		return err
	})
	return err
}

const inventoryKey = "inventory"

// keepInventory writes it to the cluster, for the clean-up of a killed run.
func (c *cluster) keepInventory(ctx context.Context, namespace string, inv inventory) error {
	data, err := json.Marshal(inv)
	if err != nil {
		return err
	}
	_, err = c.Kube.CoreV1().ConfigMaps(namespace).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: inventoryKey},
		Data: map[string]string{inventoryKey: string(data)}}, metav1.CreateOptions{})
	return err
}

func (c *cluster) readInventory(ctx context.Context, namespace string) (inventory, error) {
	m, err := c.Kube.CoreV1().ConfigMaps(namespace).Get(ctx, inventoryKey, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	inv := inventory{}
	return inv, json.Unmarshal([]byte(m.Data[inventoryKey]), &inv)
}
