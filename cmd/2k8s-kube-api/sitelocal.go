package main

import (
	"context"
	"log/slog"
	"net/http"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
	"github.com/2youio/2k8s-edge/internal/kubeapi/podaccess"
	"github.com/2youio/2k8s-edge/internal/kubeapi/sitelocal"
)

// restoreSite sets the view by the Node as last stored, so that a start offline has the site.
// With none stored only the node's own endpoints are shown until watchSite has it.
func restoreSite(c *cache.Cache, pods *podaccess.Access, node string) {
	obj, err := c.Stored(cache.Identity(edgev1.NodeUserPrefix+node), corev1.SchemeGroupVersion.WithResource("nodes"), "", node)
	n, ok := obj.(*corev1.Node)
	if err != nil || !ok {
		level := slog.LevelInfo
		if !apierrors.IsServiceUnavailable(err) && !apierrors.IsNotFound(err) { // more than not stored
			level = slog.LevelWarn
		}
		slog.Log(context.Background(), level, "site-local: only the node's own endpoints are shown until its Node is read", "err", err)
		n = &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}}
	}
	c.SetView(pods.View(sitelocal.Of(n)))
}

// watchSite keeps the view current until ctx ends. It watches the Node through the local
// listener, so that it is stored for restoreSite and the kubelet's own watch is shared.
// restored tells that restoreSite was called.
func watchSite(ctx context.Context, c *cache.Cache, pods *podaccess.Access, listen string, cert certLoader, restored bool) {
	node, err := awaitNode(ctx, "site-local", cert)
	if err != nil {
		return // ctx ended
	}
	if !restored {
		restoreSite(c, pods, node)
	}
	transport := loopback(cert, true)
	// Also one still being dialled: the server's Shutdown would wait for it.
	defer (&http.Client{Transport: transport}).CloseIdleConnections()
	rc := &rest.Config{Host: "https://" + listen, Transport: transport, UserAgent: "2k8s-kube-api-site"}
	rc.ContentType = runtime.ContentTypeProtobuf
	client, err := typedcorev1.NewForConfig(rc)
	if err != nil {
		slog.Error("site-local: the node's site is not watched", "err", err)
		return
	}
	sitelocal.Watch(ctx, client.RESTClient(), node, func(v sitelocal.View) { c.SetView(pods.View(v)) })
}
