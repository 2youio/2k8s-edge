package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"

	"github.com/2youio/2k8s-edge/internal/apitest"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

// TestBudget runs 2k8s-kube-api with the clients of a usual set of DaemonSets, each with its own ServiceAccount, and
// holds its memory against the unit's limit. BUDGET_SERVICES is the size of the cluster for a measurement.
func TestBudget(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs /proc")
	}
	size := 1000
	if s := os.Getenv("BUDGET_SERVICES"); s != "" {
		var err error
		if size, err = strconv.Atoi(s); err != nil {
			t.Fatal(err)
		}
	}
	e := newEdge(t)
	kubeletCert := e.join()
	e.api.Change(func() { e.api.Authorize = func(apitest.Request) bool { return true } })
	fillCluster(e.api, size)
	bin := filepath.Join(t.TempDir(), "2k8s-kube-api") // built without the race detector, which takes memory of its own
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	child := startChild(t, e, bin)
	t.Logf("%d Services, idle: %s", size, child.memory())

	stopClients := startClients(t, e, &kubeletCert)
	t.Logf("with all clients: %s", child.memory())

	// Each Service gets new endpoints, a tenth of them at a time.
	for round := range 10 {
		for i := range size / 10 {
			apitest.Edit(e.api, discoveryv1.SchemeGroupVersion.WithResource("endpointslices"), "apps", fmt.Sprintf("service-%d", round*(size/10)+i),
				func(s *discoveryv1.EndpointSlice) {
					s.Endpoints[0].Addresses = []string{fmt.Sprintf("10.9.%d.%d", round, i%250)}
				})
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Logf("after %d changes: %s", 10*(size/10), child.memory())
	child.checkPeak()

	stopClients()
	child.stop()
	e.stopHub()
	child = startChild(t, e, bin)
	startClients(t, e, &kubeletCert) // they list everything again
	t.Logf("started again offline: %s", child.memory())
	child.checkPeak()
}

// startClients starts the informers of the kubelet and of five DaemonSets, and waits until they have synced.
func startClients(t *testing.T, e *edge, kubeletCert *tls.Certificate) (stop func()) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	all := func(*metav1.ListOptions) {}
	ofNode := func(o *metav1.ListOptions) {
		o.FieldSelector = fields.OneTermEqualSelector("spec.nodeName", "edge-1").String()
	}
	self := func(o *metav1.ListOptions) {
		o.FieldSelector = fields.OneTermEqualSelector("metadata.name", "edge-1").String()
	}
	core := corev1.SchemeGroupVersion
	services, slices := core.WithResource("services"), discoveryv1.SchemeGroupVersion.WithResource("endpointslices")
	pods, nodes, namespaces := core.WithResource("pods"), core.WithResource("nodes"), core.WithResource("namespaces")
	type watched struct {
		what  schema.GroupVersionResource
		which func(*metav1.ListOptions)
	}
	var synced []cache.InformerSynced
	for _, c := range []struct {
		name string
		sets []watched
	}{
		{"kubelet", []watched{{pods, ofNode}, {nodes, self}, {services, all}}},
		{"kube-proxy", []watched{{services, all}, {slices, all}, {nodes, self}}},
		{"coredns", []watched{{services, all}, {slices, all}, {namespaces, all}}},
		{"cni", []watched{{pods, ofNode}, {nodes, all}, {namespaces, all}}},
		{"logs", []watched{{pods, ofNode}, {namespaces, all}}},
		{"metrics", []watched{{pods, ofNode}, {nodes, all}, {services, all}, {slices, all}}},
	} {
		client := e.client("", kubeletCert)
		if c.name != "kubelet" {
			e.api.Change(func() {
				e.api.Users[c.name] = authnv1.UserInfo{Username: "system:serviceaccount:kube-system:" + c.name}
			})
			client = e.client(c.name, nil)
		}
		for _, s := range c.sets {
			inf, err := informers.NewSharedInformerFactoryWithOptions(client, 0, informers.WithTweakListOptions(s.which)).ForResource(s.what)
			if err != nil {
				t.Fatal(err)
			}
			go inf.Informer().Run(ctx.Done())
			synced = append(synced, inf.Informer().HasSynced)
		}
	}
	limit, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if !cache.WaitForCacheSync(limit.Done(), synced...) {
		t.Fatal("the clients have not synced")
	}
	return stop
}

// fillCluster makes Services of ten endpoints each, a node for each ten, and 60 pods on edge-1.
func fillCluster(api *apitest.Server, size int) {
	managed := func(manager string) []metav1.ManagedFieldsEntry {
		return []metav1.ManagedFieldsEntry{{Manager: manager, Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: "v1",
			FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:labels":{".":{},"f:app":{},"f:release":{}}},"f:spec":{"f:ports":{},"f:selector":{}}}`)}}}
	}
	meta := func(name, namespace string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: namespace, ManagedFields: managed("deployer"),
			Labels:      map[string]string{"app": name, "app.kubernetes.io/name": name, "app.kubernetes.io/managed-by": "Helm", "release": "stable"},
			Annotations: map[string]string{"meta.helm.sh/release-name": name, "meta.helm.sh/release-namespace": namespace}}
	}
	for i := range max(size/20, 1) {
		api.Put(&corev1.Namespace{ObjectMeta: meta(fmt.Sprintf("team-%d", i), "")})
	}
	for i := range max(size/10, 1) {
		n := &corev1.Node{ObjectMeta: meta(fmt.Sprintf("node-%d", i), "")}
		for j := range 50 { // as a node reports them
			n.Status.Images = append(n.Status.Images, corev1.ContainerImage{SizeBytes: 1 << 26,
				Names: []string{fmt.Sprintf("registry.example.com/team/image-%d@sha256:%064d", j, j), fmt.Sprintf("registry.example.com/team/image-%d:1.0.%d", j, i)}})
		}
		api.Put(n)
	}
	for i := range 60 {
		p := &corev1.Pod{ObjectMeta: meta(fmt.Sprintf("pod-%d", i), "apps")}
		p.Spec.NodeName = "edge-1"
		for c := range 2 {
			p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: fmt.Sprintf("c%d", c), Image: "registry.example.com/team/image:1.0",
				Env: []corev1.EnvVar{{Name: "SETTINGS", Value: strings.Repeat("x", 1000)}}})
		}
		api.Put(p)
	}
	for i := range size {
		name := fmt.Sprintf("service-%d", i)
		s := &corev1.Service{ObjectMeta: meta(name, "apps")}
		s.Spec = corev1.ServiceSpec{ClusterIP: fmt.Sprintf("10.96.%d.%d", i/250, i%250), Selector: map[string]string{"app": name},
			Ports: []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromInt32(8080)}, {Name: "metrics", Port: 9090, TargetPort: intstr.FromInt32(9090)}}}
		api.Put(s)
		es := &discoveryv1.EndpointSlice{ObjectMeta: meta(name, "apps"), AddressType: discoveryv1.AddressTypeIPv4,
			Ports: []discoveryv1.EndpointPort{{Name: ptr.To("http"), Port: ptr.To[int32](8080)}, {Name: ptr.To("metrics"), Port: ptr.To[int32](9090)}}}
		es.Labels[discoveryv1.LabelServiceName] = name
		for j := range 10 {
			es.Endpoints = append(es.Endpoints, discoveryv1.Endpoint{Addresses: []string{fmt.Sprintf("10.%d.%d.%d", 10+j, i/250, i%250)},
				Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true), Serving: ptr.To(true), Terminating: ptr.To(false)},
				NodeName:   ptr.To(fmt.Sprintf("node-%d", j)), Zone: ptr.To("site-1"),
				TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: "apps", Name: fmt.Sprintf("%s-%d", name, j), UID: "0c1b8a4e-0000-0000-0000-000000000000"}})
		}
		api.Put(es)
	}
}

// child is 2k8s-kube-api in a process of its own.
type child struct {
	t    *testing.T
	pid  int
	db   string
	most atomic.Int64 // memory of its own; pages of files can be taken back
	stop func()
}

func startChild(t *testing.T, e *edge, bin string) *child {
	t.Helper()
	cmd := exec.Command(bin, e.args...)
	cmd.Env = append(os.Environ(), unitSettings(t, "Environment")...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	c := &child{t: t, pid: cmd.Process.Pid, db: filepath.Join(e.dir, "cache.db")}
	c.stop = tunneltest.Run(t, func(ctx context.Context) error {
		for ctx.Err() == nil {
			if own, err := c.status("RssAnon"); err == nil {
				c.most.Store(max(c.most.Load(), own))
			}
			time.Sleep(5 * time.Millisecond)
		}
		_ = cmd.Process.Signal(os.Interrupt)
		return cmd.Wait()
	})
	tunneltest.Eventually(t, func() bool { return listens(e.addr) })
	return c
}

var statusLine = regexp.MustCompile(`(?m)^(\w+):\s+(\d+) kB$`)

// status is a line of the process's /proc/<pid>/status in bytes.
func (c *child) status(key string) (int64, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", c.pid))
	if err != nil {
		return 0, err
	}
	for _, m := range statusLine.FindAllStringSubmatch(string(data), -1) {
		if m[1] == key {
			kib, err := strconv.ParseInt(m[2], 10, 64)
			return kib << 10, err
		}
	}
	return 0, fmt.Errorf("no %s in %s", key, data)
}

// checkPeak holds the most memory that it took against the unit's limit.
func (c *child) checkPeak() {
	c.t.Helper()
	if peak, limit := c.most.Load(), unitMiB(c.t, "MemoryMax", "%dM")<<20; peak == 0 || peak > limit {
		c.t.Errorf("it took %d MiB, the unit's limit is %d MiB", peak>>20, limit>>20)
	}
}

func (c *child) memory() string {
	c.t.Helper()
	info, err := os.Stat(c.db)
	if err != nil {
		c.t.Fatal(err)
	}
	own, err := c.status("RssAnon")
	if err != nil {
		c.t.Fatal(err)
	}
	files, err := c.status("RssFile")
	if err != nil {
		c.t.Fatal(err)
	}
	return fmt.Sprintf("%d MiB of its own, %d at most, and %d of files; cache.db %d MiB", own>>20, c.most.Load()>>20, files>>20, info.Size()>>20)
}

// unitSettings are the values of a setting of the unit.
func unitSettings(t *testing.T, key string) (values []string) {
	t.Helper()
	unit, err := os.ReadFile("../../deploy/node/2k8s-kube-api.service")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(unit)) {
		if v, ok := strings.CutPrefix(line, key+"="); ok {
			values = append(values, strings.TrimSpace(v))
		}
	}
	return values
}

// unitMiB is the number in the unit's setting.
func unitMiB(t *testing.T, key, format string) (mib int64) {
	t.Helper()
	if _, err := fmt.Sscanf(strings.Join(unitSettings(t, key), " "), format, &mib); err != nil {
		t.Fatalf("the unit's %s: %v", key, err)
	}
	return mib
}

func TestUnitLimits(t *testing.T) {
	if soft, hard := unitMiB(t, "Environment", "GOMEMLIMIT=%dMiB"), unitMiB(t, "MemoryMax", "%dM"); soft >= hard {
		t.Errorf("GOMEMLIMIT of %d MiB must stay below MemoryMax of %d MiB", soft, hard)
	}
}
