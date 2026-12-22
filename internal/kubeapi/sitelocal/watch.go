package sitelocal

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/tools/cache"
)

// Watch passes set the View of the Node named node, now and at every change of the Node, until
// ctx ends. c is a core/v1 client. A deleted Node changes nothing: it may be registering anew.
func Watch(ctx context.Context, c cache.Getter, node string, set func(View)) {
	lw := cache.NewListWatchFromClient(c, "nodes", metav1.NamespaceAll, fields.OneTermEqualSelector(metav1.ObjectNameField, node))
	seen := func(o any) { set(Of(o.(*corev1.Node))) }
	_, ctl := cache.NewInformerWithOptions(cache.InformerOptions{ListerWatcher: lw, ObjectType: &corev1.Node{},
		Transform: func(o any) (any, error) {
			if n, ok := o.(*corev1.Node); ok { // keep no more than Of needs
				n.ManagedFields, n.Spec, n.Status = nil, corev1.NodeSpec{}, corev1.NodeStatus{}
			}
			return o, nil
		},
		Handler: cache.ResourceEventHandlerFuncs{AddFunc: seen, UpdateFunc: func(_, n any) { seen(n) }}})
	ctl.RunWithContext(ctx)
}
