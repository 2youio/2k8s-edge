package agent

import (
	"context"
	"maps"
	"sync"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

// Watch wakes the Agent of a node, through a channel with room for one, when the Node's target
// or labels, the kubelet's config or the settings change, until ctx ends.
func Watch(ctx context.Context, c kubernetes.Interface, node string, wake chan<- struct{}) {
	var wg sync.WaitGroup
	defer wg.Wait()
	rest := c.CoreV1().RESTClient()
	wg.Go(func() {
		watchOne(ctx, cache.NewListWatchFromClient(rest, "nodes", metav1.NamespaceAll, named(node)), &corev1.Node{}, wake,
			func(o, n any) bool {
				a, b := o.(*corev1.Node), n.(*corev1.Node)
				return a.Annotations[edgev1.AnnotationTargetVersion] != b.Annotations[edgev1.AnnotationTargetVersion] ||
					!maps.Equal(a.Labels, b.Labels)
			})
	})
	for _, name := range []string{ConfigName, edgev1.NodeSettingsName} {
		wg.Go(func() {
			watchOne(ctx, cache.NewListWatchFromClient(rest, "configmaps", ConfigNamespace, named(name)), &corev1.ConfigMap{}, wake,
				func(o, n any) bool { return !maps.Equal(o.(*corev1.ConfigMap).Data, n.(*corev1.ConfigMap).Data) })
		})
	}
}

func named(name string) fields.Selector {
	return fields.OneTermEqualSelector(metav1.ObjectNameField, name)
}

func watchOne(ctx context.Context, lw cache.ListerWatcher, obj runtime.Object, wake chan<- struct{}, changed func(o, n any) bool) {
	send := func() {
		select {
		case wake <- struct{}{}:
		default: // one is waiting already
		}
	}
	_, ctl := cache.NewInformerWithOptions(cache.InformerOptions{ListerWatcher: lw, ObjectType: obj,
		Handler: cache.ResourceEventHandlerFuncs{
			AddFunc: func(any) { send() },
			UpdateFunc: func(o, n any) {
				if changed(o, n) {
					send()
				}
			},
			DeleteFunc: func(any) { send() },
		}})
	ctl.RunWithContext(ctx)
}
