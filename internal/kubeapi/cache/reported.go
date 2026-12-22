package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/utils/ptr"
)

const (
	// maxPodStatus bounds the size of a patch of a pod's status, as the apiserver does.
	maxPodStatus = 3 << 20
	// reportsSettle is how long reports are collected before clients see them: after a reboot
	// those of all pods come at once.
	reportsSettle = 100 * time.Millisecond
	// reportsPoll is how often reports are compared with what the apiserver has, and how often
	// clients get news of them at most.
	reportsPoll = time.Second
	// reportLasts is how long a delivered report still stands in for the pod's old address, which
	// EndpointSlices have until their controller has seen the new one.
	reportLasts = 30 * time.Second
)

// podReport is the status of a pod of this node that the kubelet could not deliver.
type podReport struct {
	Namespace string           `json:"namespace"`
	Name      string           `json:"name"`
	Status    corev1.PodStatus `json:"status"`
	// patch made Status of the pod at resourceVersion of; the kubelet repeats it.
	patch []byte
	of    string
	// delivered is when the apiserver got it, zero before.
	delivered time.Time
}

func (p podReport) pending() bool { return p.delivered.IsZero() }

// reports are the podReports by the pods' UIDs, on disk until they are delivered.
type reports struct {
	mu      sync.Mutex
	pods    map[types.UID]podReport
	dirty   bool // since they were shown last
	changed chan struct{}
}

// note makes keepReports show the reports as they are now. r.mu is held.
func (r *reports) note() {
	r.dirty = true
	select {
	case r.changed <- struct{}{}:
	default:
	}
}

// podStatusPath returns the pod whose status r patches as the kubelet does, if it is one.
func podStatusPath(r *http.Request) (types.NamespacedName, bool) {
	pod, ok := subresourcePath(r, http.MethodPatch, podsResource.Resource, "status")
	return pod, ok && plainPath(r.URL.Path) && r.Header.Get("Content-Type") == string(types.StrategicMergePatchType)
}

// servePodStatus passes the kubelet's patch of a pod's status on. With the apiserver out of reach
// it is refused, for the kubelet to send it again, but the node's other clients see it.
func (c *Cache) servePodStatus(w http.ResponseWriter, r *http.Request, cl *client, pod types.NamespacedName) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPodStatus))
	if err != nil {
		writeStatus(w, r, apierrors.NewBadRequest("reading the patch: "+err.Error()))
		return
	}
	resp, answer, err := c.sendBody(r, cl, body)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		if err := c.report(cl, pod, body); err != nil {
			c.cfg.Logf("cache: the kubelet's status of pod %s is not shown: %v", pod, err)
		}
		// Without Retry-After: client-go would repeat the request for 50 s, and the kubelet sends
		// the status of one pod after the other. It tries all of them again every 10 s.
		writeStatus(w, r, apierrors.NewServiceUnavailable("the apiserver is unreachable: the pod's status is not delivered"))
		return
	}
	switch resp.StatusCode {
	case http.StatusOK:
		c.reportDelivered(answer)
	case http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity: // others may pass
		c.reportRefused(pod)
	}
	copyAnswer(w, resp, answer)
}

// report keeps the status that patch makes of a pod. The kubelet made it from the pod as stored.
func (c *Cache) report(cl *client, name types.NamespacedName, patch []byte) error {
	obj, err := c.storedObject(cl.id, selector{Get: true, Version: podsResource.Version, Resource: podsResource.Resource,
		Namespace: name.Namespace, Name: name.Name})
	if err != nil {
		return err
	}
	pod, ok := obj.(*corev1.Pod)
	if node, _ := cl.id.node(); !ok || pod.Spec.NodeName != node {
		return errors.New("not a pod of this node")
	}
	c.reports.mu.Lock()
	defer c.reports.mu.Unlock()
	have, ok := c.reports.pods[pod.UID]
	pending := ok && have.pending()
	if pending && have.of == pod.ResourceVersion && bytes.Equal(have.patch, patch) {
		return nil
	}
	now, err := patchedPod(pod, patch)
	if err != nil {
		return err
	}
	if now.UID != pod.UID {
		return errors.New("the patch is of another pod of this name")
	}
	if sameToClients(&pod.Status, &now.Status) { // it is what clients see without
		if !pending {
			return nil
		}
		delete(c.reports.pods, pod.UID)
		c.reports.note()
		return dropRecords(c.cfg.Store, bucketReports, slices.Values([]types.UID{pod.UID}))
	}
	p := podReport{Namespace: pod.Namespace, Name: pod.Name, Status: now.Status, patch: patch, of: pod.ResourceVersion}
	c.reports.pods[pod.UID] = p
	if !pending || !equality.Semantic.DeepEqual(have.Status, p.Status) {
		c.reports.note()
	}
	if pending && sameToClients(&have.Status, &p.Status) {
		return nil // after a restart the kubelet tells the rest again
	}
	return c.cfg.Store.putRecord(bucketReports, string(pod.UID), p)
}

func patchedPod(pod *corev1.Pod, patch []byte) (*corev1.Pod, error) {
	old, err := json.Marshal(pod)
	if err != nil {
		return nil, err
	}
	merged, err := strategicpatch.StrategicMergePatch(old, patch, corev1.Pod{})
	if err != nil {
		return nil, err
	}
	now := &corev1.Pod{}
	return now, json.Unmarshal(merged, now)
}

// sameToClients reports whether a and b say the same of where a pod is and whether it serves.
func sameToClients(a, b *corev1.PodStatus) bool {
	return a.Phase == b.Phase && podReady(a) == podReady(b) && slices.Equal(a.PodIPs, b.PodIPs)
}

func podReady(s *corev1.PodStatus) bool {
	return slices.ContainsFunc(s.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

// reportDelivered notes that the apiserver has the status of the pod in its answer.
func (c *Cache) reportDelivered(answer []byte) {
	c.reports.mu.Lock()
	defer c.reports.mu.Unlock()
	if len(c.reports.pods) == 0 {
		return
	}
	obj, err := decode(answer)
	pod, ok := obj.(*corev1.Pod)
	if err != nil || !ok {
		return
	}
	if p, ok := c.reports.pods[pod.UID]; ok && c.reports.deliver(p, pod) {
		c.dropReports(pod.UID)
	}
}

// reportRefused drops the report of a pod whose status the apiserver does not take.
func (c *Cache) reportRefused(pod types.NamespacedName) {
	c.reports.mu.Lock()
	defer c.reports.mu.Unlock()
	for uid, p := range c.reports.pods {
		if p.pending() && p.Namespace == pod.Namespace && p.Name == pod.Name {
			delete(c.reports.pods, uid)
			c.reports.note()
			c.dropReports(uid)
		}
	}
}

// deliver notes that the apiserver has report p of pod, or a later one, and reports whether that
// is news. r.mu is held.
func (r *reports) deliver(p podReport, pod *corev1.Pod) bool {
	was := p.pending()
	if was || !sameToClients(&p.Status, &pod.Status) {
		r.note()
	}
	if was {
		p.delivered = time.Now()
	}
	p.Status, p.patch = pod.Status, nil
	r.pods[pod.UID] = p
	return was
}

// dropReports takes reports off the disk.
func (c *Cache) dropReports(pods ...types.UID) {
	if err := dropRecords(c.cfg.Store, bucketReports, slices.Values(pods)); err != nil {
		c.cfg.Logf("cache: dropping delivered statuses of pods: %v", err)
	}
}

// keepReports shows clients the reports as they come and go, until ctx ends.
func (c *Cache) keepReports(ctx context.Context) {
	var last time.Time // they were shown
	for {
		c.reports.mu.Lock()
		var poll <-chan time.Time
		if len(c.reports.pods) > 0 {
			poll = time.After(reportsPoll)
		}
		c.reports.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-c.reports.changed:
			select {
			case <-ctx.Done():
				return
			case <-time.After(max(reportsSettle, reportsPoll-time.Since(last))):
			}
		case <-poll:
		}
		if !c.offline() { // else nothing comes from the apiserver
			if err := c.settleReports(); err != nil {
				c.cfg.Logf("cache: the kubelet's undelivered statuses: %v", err)
			}
		}
		if c.showReports() {
			last = time.Now()
		}
	}
}

// settleReports drops the reports of pods that are gone, and those delivered long enough ago.
// The apiserver may have got one whose answer was lost: the kubelet does not send it again.
func (c *Cache) settleReports() error {
	name, err := c.cfg.KubeletName()
	if err != nil {
		return nil // no certificate now
	}
	set := podsOfNode(Identity(name)).key()
	if m, err := c.cfg.Store.meta(name, set); err != nil || !m.stored() {
		return err
	}
	c.reports.mu.Lock()
	defer c.reports.mu.Unlock()
	var done []types.UID // on disk
	defer func() { c.dropReports(done...) }()
	for uid, p := range c.reports.pods {
		if !p.pending() {
			if time.Since(p.delivered) > reportLasts {
				delete(c.reports.pods, uid)
				c.reports.note()
			}
			continue
		}
		data, err := c.cfg.Store.object(name, set, objectKey(p.Namespace, p.Name))
		if err != nil {
			return err
		}
		var pod *corev1.Pod
		if data != nil {
			obj, err := decode(data)
			if err != nil {
				return err
			}
			pod, _ = obj.(*corev1.Pod)
		}
		switch {
		case pod == nil || pod.UID != uid:
			delete(c.reports.pods, uid)
			c.reports.note()
		case sameToClients(&pod.Status, &p.Status):
			c.reports.deliver(p, pod)
		default:
			continue
		}
		done = append(done, uid)
	}
	return nil
}

// showReports changes how clients see objects to the present reports, if they are others.
func (c *Cache) showReports() bool {
	c.reports.mu.Lock()
	dirty := c.reports.dirty
	var shown *shownReports
	if dirty {
		shown = c.shownReports()
	}
	c.reports.mu.Unlock()
	if dirty {
		c.changeView(func(base View, _ *shownReports) (View, *shownReports) { return base, shown })
	}
	return dirty
}

// shownReports is a copy of the reports, nil if there are none. c.reports.mu is held.
func (c *Cache) shownReports() *shownReports {
	c.reports.dirty = false
	if len(c.reports.pods) == 0 {
		return nil
	}
	return &shownReports{pods: maps.Clone(c.reports.pods), service: c.anyService}
}

// anyService finds a Service that is stored for anyone, nil if none is.
func (c *Cache) anyService(name types.NamespacedName) *corev1.Service {
	data, err := c.cfg.Store.newestOfAny(servicesResource, name.String())
	if err != nil || data == nil {
		return nil
	}
	obj, _ := decode(data)
	svc, _ := obj.(*corev1.Service)
	return svc
}

// shownReports never changes.
type shownReports struct {
	pods    map[types.UID]podReport
	service func(types.NamespacedName) *corev1.Service
	asked   sync.Map // what leavesOut said
}

// reportedView is what view base makes of objects with the kubelet's reports in them.
type reportedView struct {
	base View // nil for none
	*shownReports
}

var (
	endpointSlicesResource = discoveryv1.SchemeGroupVersion.WithResource("endpointslices")
	endpointsResource      = corev1.SchemeGroupVersion.WithResource("endpoints")
)

// mayBeReported reports whether client id sees gvr's objects with reports in them. The kubelet sees
// pods as the apiserver has them: one with its own report in it would look delivered.
func mayBeReported(id Identity, gvr schema.GroupVersionResource) bool {
	_, kubelet := id.node()
	return gvr == endpointSlicesResource || gvr == endpointsResource || (gvr == podsResource && !kubelet)
}

// Covers implements View.
func (v reportedView) Covers(gvr schema.GroupVersionResource) bool {
	return mayBeReported("", gvr) || (v.base != nil && v.base.Covers(gvr))
}

// Apply implements View.
func (v reportedView) Apply(obj runtime.Object) runtime.Object {
	switch o := obj.(type) {
	case *corev1.Pod:
		obj = v.pod(o)
	case *discoveryv1.EndpointSlice:
		obj = v.slice(o)
	case *corev1.Endpoints:
		obj = v.endpoints(o)
	}
	return filtered(v.base, obj)
}

// Same implements View.
func (v reportedView) Same(a, b runtime.Object) bool {
	return (v.base != nil && v.base.Same(a, b)) || equality.Semantic.DeepEqual(a, b)
}

func (v reportedView) pod(p *corev1.Pod) *corev1.Pod {
	r, ok := v.pods[p.UID]
	if !ok || (!r.pending() && slices.Equal(p.Status.PodIPs, r.Status.PodIPs)) {
		return p
	}
	out := *p
	out.Status = r.Status
	return &out
}

// at returns the present address of the pod behind address addr, of the same family, and whether
// the pod is ready; not ok if that is for the apiserver to say. Once it has the report, that is so
// but for an address that is gone.
func (v reportedView) at(ref *corev1.ObjectReference, addr string) (now string, ready, ok bool) {
	if ref == nil || ref.Kind != "Pod" {
		return "", false, false
	}
	r, ok := v.pods[ref.UID]
	was, err := netip.ParseAddr(addr)
	if !ok || err != nil {
		return "", false, false
	}
	now = addr
	for _, ip := range r.Status.PodIPs {
		if is, err := netip.ParseAddr(ip.IP); err == nil && is.Is4() == was.Is4() {
			now = ip.IP
			break
		}
	}
	return now, podReady(&r.Status), r.pending() || now != addr
}

func (v reportedView) slice(s *discoveryv1.EndpointSlice) *discoveryv1.EndpointSlice {
	var out *discoveryv1.EndpointSlice
	for i, e := range s.Endpoints {
		if len(e.Addresses) != 1 { // of a pod it has one
			continue
		}
		addr, ready, ok := v.at(e.TargetRef, e.Addresses[0])
		if !ok {
			continue
		}
		if out == nil {
			c := *s
			out = &c
			out.Endpoints = slices.Clone(s.Endpoints)
		}
		e.Addresses = []string{addr}
		e.Conditions.Serving = &ready
		if !ptr.Deref(e.Conditions.Terminating, false) && (ready || v.leavesOut(s.Namespace, s.Labels[discoveryv1.LabelServiceName])) {
			e.Conditions.Ready = &ready
		}
		out.Endpoints[i] = e
	}
	if out == nil {
		return s
	}
	return out
}

// leavesOut reports whether a Service is known to be only for pods that are ready: the members of a
// database may have to find each other before they are.
func (v reportedView) leavesOut(namespace, name string) bool {
	key := types.NamespacedName{Namespace: namespace, Name: name}
	out, ok := v.asked.Load(key)
	if !ok {
		svc := v.service(key)
		out = svc != nil && !svc.Spec.PublishNotReadyAddresses
		v.asked.Store(key, out)
	}
	return out.(bool)
}

func (v reportedView) endpoints(e *corev1.Endpoints) *corev1.Endpoints {
	out := *e
	out.Subsets = nil
	changed := false
	for _, s := range e.Subsets {
		var ready, not []corev1.EndpointAddress
		add := func(a corev1.EndpointAddress, isReady bool) {
			if addr, up, ok := v.at(a.TargetRef, a.IP); ok {
				a.IP, changed = addr, true
				// They have the Service's name.
				isReady = up || (isReady && !v.leavesOut(e.Namespace, e.Name))
			}
			if isReady {
				ready = append(ready, a)
			} else {
				not = append(not, a)
			}
		}
		for _, a := range s.Addresses {
			add(a, true)
		}
		for _, a := range s.NotReadyAddresses {
			add(a, false)
		}
		s.Addresses, s.NotReadyAddresses = ready, not
		out.Subsets = append(out.Subsets, s)
	}
	if !changed {
		return e
	}
	return &out
}
