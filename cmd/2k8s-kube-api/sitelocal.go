package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
	"github.com/2youio/2k8s-edge/internal/kubeapi/podaccess"
	"github.com/2youio/2k8s-edge/internal/kubeapi/sitelocal"
)

// storedObjects is of a cache.Cache.
type storedObjects interface {
	Stored(id cache.Identity, gvr schema.GroupVersionResource, namespace, name string) (runtime.Object, error)
}

// storedNode is the Node as the kubelet last saw it.
func storedNode(c storedObjects, node string) (*corev1.Node, error) {
	obj, err := c.Stored(cache.Identity(edgev1.NodeUserPrefix+node), corev1.SchemeGroupVersion.WithResource("nodes"), "", node)
	if err != nil {
		return nil, err
	}
	n, ok := obj.(*corev1.Node)
	if !ok {
		return nil, fmt.Errorf("a %T is stored as the Node", obj)
	}
	return n, nil
}

// restoreSite sets the view by the Node as last stored, so that a start offline has the site.
// With none stored only the node's own endpoints are shown until watchNode has it.
func restoreSite(c *cache.Cache, pods *podaccess.Access, node string) {
	n, err := storedNode(c, node)
	if err != nil {
		level := slog.LevelInfo
		if !apierrors.IsServiceUnavailable(err) && !apierrors.IsNotFound(err) { // more than not stored
			level = slog.LevelWarn
		}
		slog.Log(context.Background(), level, "site-local: only the node's own endpoints are shown until its Node is read", "err", err)
		n = &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}}
	}
	c.SetView(pods.View(sitelocal.Of(n)))
}

// watchNode keeps the view and local, the pods of the node, current until ctx ends. It watches
// through the local listener, so that the Node is stored for restoreSite and the kubelet's own
// watches are shared. restored tells that restoreSite was called.
func watchNode(ctx context.Context, c *cache.Cache, pods *podaccess.Access, local *podaccess.Pods, listen string, cert certLoader, restored bool) {
	node, err := awaitNode(ctx, "the watch of the node", cert)
	if err != nil {
		return // ctx ended
	}
	if !restored {
		restoreSite(c, pods, node)
	}
	transport := loopback(cert, true)
	// Also one still being dialled: the server's Shutdown would wait for it.
	defer (&http.Client{Transport: transport}).CloseIdleConnections()
	rc := &rest.Config{Host: "https://" + listen, Transport: transport, UserAgent: "2k8s-kube-api-node"}
	rc.ContentType = runtime.ContentTypeProtobuf
	client, err := typedcorev1.NewForConfig(rc)
	if err != nil {
		slog.Error("the node's site and pods are not watched", "err", err)
		return
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { local.Watch(ctx, client.RESTClient(), node) })
	sitelocal.Watch(ctx, client.RESTClient(), node, func(v sitelocal.View) { c.SetView(pods.View(v)) })
}
