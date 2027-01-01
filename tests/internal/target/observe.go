package target

import (
	"context"
	"maps"
	"slices"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/informers"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	crcache "sigs.k8s.io/controller-runtime/pkg/cache"
)

// Observer notes where the tests' pods ran and which images they used.
type Observer struct {
	Nodes  corelisters.NodeLister
	isMine func(*corev1.Namespace) bool

	mu   sync.Mutex
	mine map[string]bool // the namespaces of the tests
	pods map[string]*podsSeen
}

// podsSeen are the pods of a namespace, of any: that it is a test's may show only later.
type podsSeen struct {
	places map[place]bool
	images map[string]bool
}

type place struct{ pod, node string }

func (c *Cluster) Observe(ctx context.Context, mine func(*corev1.Namespace) bool) (*Observer, error) {
	f := informers.NewSharedInformerFactoryWithOptions(c.Kube, 0, informers.WithTransform(crcache.TransformStripManagedFields()))
	core := f.Core().V1()
	o := &Observer{isMine: mine, Nodes: core.Nodes().Lister(), mine: map[string]bool{}, pods: map[string]*podsSeen{}}
	each := func(add func(any)) cache.ResourceEventHandlerFuncs {
		return cache.ResourceEventHandlerFuncs{AddFunc: add, UpdateFunc: func(_, v any) { add(v) }}
	}
	if _, err := core.Namespaces().Informer().AddEventHandler(each(o.namespace)); err != nil {
		return nil, err
	}
	if _, err := core.Pods().Informer().AddEventHandler(each(o.pod)); err != nil {
		return nil, err
	}
	f.Start(ctx.Done())
	return o, nil
}

func (o *Observer) namespace(v any) {
	if ns := v.(*corev1.Namespace); o.isMine(ns) {
		o.mu.Lock()
		defer o.mu.Unlock()
		o.mine[ns.Name] = true
	}
}

func (o *Observer) pod(v any) {
	p := v.(*corev1.Pod)
	if p.Spec.NodeName == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	seen := o.pods[p.Namespace]
	if seen == nil {
		seen = &podsSeen{places: map[place]bool{}, images: map[string]bool{}}
		o.pods[p.Namespace] = seen
	}
	seen.places[place{p.Name, p.Spec.NodeName}] = true
	// Some tests want a pull to fail: only an image that is there has an ID.
	pulled := map[string]bool{}
	for _, s := range slices.Concat(p.Status.InitContainerStatuses, p.Status.ContainerStatuses) {
		pulled[s.Name] = s.ImageID != ""
	}
	for _, c := range slices.Concat(p.Spec.InitContainers, p.Spec.Containers) {
		if pulled[c.Name] {
			seen.images[c.Image] = true
		}
	}
}

// Seen returns the number of test pods by node, those that ran on no target node, and the images.
func (o *Observer) Seen(targets []string) (perNode map[string]int, elsewhere, images []string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	perNode = map[string]int{}
	used := map[string]bool{}
	for ns := range o.mine {
		seen := o.pods[ns]
		if seen == nil {
			continue
		}
		for p := range seen.places {
			perNode[p.node]++
			if !slices.Contains(targets, p.node) {
				elsewhere = append(elsewhere, ns+"/"+p.pod+" on "+p.node)
			}
		}
		maps.Copy(used, seen.images)
	}
	slices.Sort(elsewhere)
	return perNode, elsewhere, slices.Sorted(maps.Keys(used))
}
