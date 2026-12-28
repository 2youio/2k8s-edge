package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/2youio/2k8s-edge/internal/kubeapi/offlinewrites"
)

// node is a cache in front of a real apiserver, behind a connection that fails, and what runs on the node.
type node struct {
	t       *testing.T
	core    *http.Client // of an administrator
	server  *url.URL
	dir     string
	token   string
	presets offlinewrites.Preset
	tun     *fakeTunnel
	offline atomic.Bool
	lose    atomic.Bool // the answers to writes
	slow    atomic.Bool // the answers, so that some come when the node is offline
	front   *httptest.Server

	cur atomic.Pointer[instance]

	mu       sync.Mutex
	inUse    map[int64]string // the address that each running sandbox was told is its own
	alive    map[string]bool  // also those that are starting
	started  int
	refusals int
}

// instance is one run of the cache.
type instance struct {
	cache   *Cache
	store   *Store
	crashed atomic.Bool // what it answers now never arrives
}

const (
	addresses = 16
	block     = widgets + "/block"
)

// realAPIServer starts etcd and kube-apiserver from KUBEBUILDER_ASSETS.
func realAPIServer(t *testing.T) *rest.Config {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS names no directory with etcd and kube-apiserver")
	}
	crd := func(plural, kind string) *apiextensionsv1.CustomResourceDefinition {
		keep := true
		return &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: plural + ".example.com"},
			Spec: apiextensionsv1.CustomResourceDefinitionSpec{Group: "example.com", Scope: apiextensionsv1.ClusterScoped,
				Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: plural, Kind: kind},
				Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true,
					Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
						Type: "object", XPreserveUnknownFields: &keep}}}}}}
	}
	te := &envtest.Environment{CRDs: []*apiextensionsv1.CustomResourceDefinition{crd("widgets", "Widget"), crd("gadgets", "Gadget")}}
	cfg, err := te.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = te.Stop() })
	return cfg
}

func newNode(t *testing.T) *node {
	cfg := realAPIServer(t)
	core, err := rest.HTTPClientFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	n := &node{t: t, core: core, dir: t.TempDir(), inUse: map[int64]string{}, alive: map[string]bool{}}
	if n.server, err = url.Parse(strings.TrimSuffix(cfg.Host, "/")); err != nil {
		t.Fatal(err)
	}
	if n.presets, err = offlinewrites.Parse([]byte(localWritesConfig)); err != nil {
		t.Fatal(err)
	}
	for _, list := range []string{widgets, gadgets} {
		waitFor(t, 30*time.Second, list, func() bool {
			code, _ := n.onCore(http.MethodPost, list+"?dryRun=All", nil)
			return code != http.StatusNotFound && code != 0
		})
	}
	cs := kubernetes.NewForConfigOrDie(cfg)
	ctx := t.Context()
	_, err = cs.CoreV1().ServiceAccounts("default").Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "a"}}, metav1.CreateOptions{})
	_, rerr := cs.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "a"},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: "default", Name: "a"}}}, metav1.CreateOptions{})
	tok, terr := cs.CoreV1().ServiceAccounts("default").CreateToken(ctx, "a", &authnv1.TokenRequest{}, metav1.CreateOptions{})
	if err := errors.Join(err, rerr, terr); err != nil {
		t.Fatal(err)
	}
	n.token = tok.Status.Token
	anonymous := rest.AnonymousClientConfig(cfg)
	tlsConfig, err := rest.TLSConfigFor(anonymous)
	if err != nil {
		t.Fatal(err)
	}
	n.tun = newTunnel(&http.Transport{TLSClientConfig: tlsConfig})
	n.front = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		in := n.cur.Load()
		if in == nil {
			panic(http.ErrAbortHandler)
		}
		rec := httptest.NewRecorder()
		in.cache.ServeHTTP(rec, r)
		if in.crashed.Load() {
			panic(http.ErrAbortHandler)
		}
		maps.Copy(w.Header(), rec.Header())
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	t.Cleanup(n.front.Close)
	return n
}

func (n *node) start() {
	store, err := OpenStore(filepath.Join(n.dir, "cache.db"))
	if err != nil {
		n.t.Fatal(err)
	}
	c, err := New(Config{Server: n.server, Store: store, OfflineWrites: n.presets, LocalWritesFile: filepath.Join(n.dir, "local-writes.db"),
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			resp, err := n.tun.RoundTrip(r)
			if err == nil && r.Method != http.MethodGet && n.lose.Load() {
				resp.Body.Close()
				return nil, errors.New("answer lost")
			}
			if n.slow.Load() {
				time.Sleep(rand.N(150 * time.Millisecond))
			}
			return resp, err
		}),
		KubeletTransport: roundTripperFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("no kubelet") }),
		KubeletName:      func() (string, error) { return kubeletUser, nil },
		Offline:          n.offline.Load, DeliverEvery: 20 * time.Millisecond, Logf: func(string, ...any) {}})
	if err != nil {
		n.t.Fatal(err)
	}
	n.cur.Store(&instance{cache: c, store: store})
}

// crash stops the cache, and leaves of its file of local writes what is on disk at some moment.
func (n *node) crash() {
	in := n.cur.Swap(nil)
	in.crashed.Store(true)
	path := in.cache.cfg.LocalWritesFile
	in.cache.local.mu.Lock()
	data, err := os.ReadFile(path)
	marked, merr := exists(undeliveredFile(path))
	in.cache.local.mu.Unlock()
	in.cache.Close()
	if err := errors.Join(err, merr, in.store.Close(), os.WriteFile(path, data, 0o600)); err != nil {
		n.t.Error(err)
	}
	if marked {
		err = os.WriteFile(undeliveredFile(path), nil, 0o600)
	} else if err = os.Remove(undeliveredFile(path)); errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		n.t.Error(err)
	}
}

// request is one to base; a code of 0 is of no answer.
func (n *node) request(c *http.Client, base, method, path string, body any) (int, *unstructured.Unstructured) {
	data := []byte{}
	if body != nil {
		data, _ = json.Marshal(body)
	}
	req, _ := http.NewRequest(method, base+path, bytes.NewReader(data))
	req.Header.Set("Content-Type", mediaJSON)
	if c != n.core {
		req.Header.Set("Authorization", "Bearer "+n.token)
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	if data, err = io.ReadAll(resp.Body); err != nil {
		return 0, nil
	}
	obj, _ := decode(data)
	u, _ := obj.(*unstructured.Unstructured)
	return resp.StatusCode, u
}

func (n *node) do(method, path string, body any) (int, *unstructured.Unstructured) {
	return n.request(http.DefaultClient, n.front.URL, method, path, body)
}

func (n *node) onCore(method, path string, body any) (int, *unstructured.Unstructured) {
	return n.request(n.core, n.server.String(), method, path, body)
}

// allocations are the addresses in the block, by the sandbox that has them.
func allocations(b *unstructured.Unstructured) map[string]int64 {
	out := map[string]int64{}
	m, _, _ := unstructured.NestedMap(b.Object, "spec", "allocations")
	for a, id := range m {
		n, _ := strconv.ParseInt(a, 10, 64)
		out[id.(string)] = n
	}
	return out
}

func withAllocations(b *unstructured.Unstructured, a map[string]int64) *unstructured.Unstructured {
	b = b.DeepCopy()
	m := map[string]any{}
	for id, n := range a {
		m[strconv.FormatInt(n, 10)] = id
	}
	_ = unstructured.SetNestedMap(b.Object, m, "spec", "allocations")
	return b
}

// startSandbox gets an address as Calico does: the handle first, then the block, again after a conflict.
func (n *node) startSandbox(id string) bool {
	if code, _ := n.do(http.MethodGet, gadgets+"/"+id, nil); code != http.StatusNotFound {
		return false
	}
	code, b := n.do(http.MethodGet, block, nil)
	if code != http.StatusOK || b == nil {
		return false
	}
	if code, _ := n.do(http.MethodPost, gadgets, gadget(id)); code != http.StatusCreated {
		return false
	}
	for range 20 {
		have := allocations(b)
		free := int64(-1)
		taken := slices.Collect(maps.Values(have))
		for a := range int64(addresses) {
			if !slices.Contains(taken, a) {
				free = a
				break
			}
		}
		if free < 0 {
			return false
		}
		have[id] = free
		code, _ := n.do(http.MethodPut, block, withAllocations(b, have))
		if code == http.StatusOK {
			n.mu.Lock()
			defer n.mu.Unlock()
			if other, ok := n.inUse[free]; ok {
				n.t.Errorf("address %d was given to %s, but %s has it", free, id, other)
			}
			n.inUse[free] = id
			n.started++
			return true
		}
		if code != http.StatusConflict {
			return false
		}
		if code, b = n.do(http.MethodGet, block, nil); code != http.StatusOK || b == nil {
			return false
		}
	}
	return false
}

// stopSandbox frees the address of a sandbox that has ended, and reports whether that is done.
func (n *node) stopSandbox(id string) bool {
	code, h := n.do(http.MethodGet, gadgets+"/"+id, nil)
	if code == http.StatusNotFound {
		return true
	}
	if code != http.StatusOK || h == nil {
		return false
	}
	for {
		code, b := n.do(http.MethodGet, block, nil)
		if code != http.StatusOK || b == nil {
			return false
		}
		have := allocations(b)
		if _, ok := have[id]; !ok {
			break
		}
		delete(have, id)
		if code, _ = n.do(http.MethodPut, block, withAllocations(b, have)); code == http.StatusOK {
			break
		} else if code != http.StatusConflict {
			return false
		}
	}
	code, _ = n.do(http.MethodDelete, gadgets+"/"+id, jsonObj{"kind": "DeleteOptions", "apiVersion": "v1", "preconditions": jsonObj{"uid": h.GetUID()}})
	return code == http.StatusOK || code == http.StatusNotFound
}

// collectGarbage frees addresses on the core, as Calico's kube-controllers do when a pod is gone there.
func (n *node) collectGarbage(gone func(id string) bool) {
	for {
		_, b := n.onCore(http.MethodGet, block, nil)
		if b == nil {
			return
		}
		have := allocations(b)
		var freed []string
		for id := range have {
			if gone(id) {
				freed = append(freed, id)
				delete(have, id)
			}
		}
		if len(freed) == 0 {
			return
		}
		if code, _ := n.onCore(http.MethodPut, block, withAllocations(b, have)); code == http.StatusOK {
			for _, id := range freed {
				n.onCore(http.MethodDelete, gadgets+"/"+id, nil)
			}
			return
		}
	}
}

func (n *node) setAlive(id string, is bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if is {
		n.alive[id] = true
		return
	}
	delete(n.alive, id)
	maps.DeleteFunc(n.inUse, func(_ int64, v string) bool { return v == id })
}

func (n *node) isGone(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return !n.alive[id]
}

// Sandboxes start and stop at random, while the connection breaks, answers are lost, the cache crashes and the core
// frees addresses. No two may have one address, and at the end the core has what the node has.
func TestLocalWritesAtRandom(t *testing.T) {
	n := newNode(t)
	if code, _ := n.onCore(http.MethodPost, widgets, custom("Widget", "block", jsonObj{"owner": mine})); code != http.StatusCreated {
		t.Fatal(code)
	}
	n.start()
	defer func() {
		if in := n.cur.Load(); in != nil {
			in.cache.Close()
			in.store.Close()
		}
	}()
	seed := uint64(time.Now().UnixNano())
	long := 15 * time.Second
	if s := os.Getenv("LOCAL_WRITES_SEED"); s != "" {
		seed, _ = strconv.ParseUint(s, 10, 64)
	}
	if d, err := time.ParseDuration(os.Getenv("LOCAL_WRITES_TIME")); err == nil {
		long = d
	}
	t.Logf("LOCAL_WRITES_SEED=%d", seed)
	ctx, stop := context.WithTimeout(t.Context(), long)
	defer stop()
	var quiet sync.RWMutex // held in an outage in which nothing is written on the node
	var workers sync.WaitGroup
	for w := range 6 {
		workers.Go(func() {
			rnd := rand.New(rand.NewPCG(seed, uint64(w)))
			var mine, ending []string
			for i := 0; ctx.Err() == nil; i++ {
				quiet.RLock()
				if len(mine) < 3 && rnd.IntN(2) == 0 {
					id := fmt.Sprintf("s%d-%d", w, i)
					n.setAlive(id, true)
					if n.startSandbox(id) {
						mine = append(mine, id)
					} else { // the kubelet stops it, and tries another
						ending = append(ending, id)
						n.setAlive(id, false)
						n.mu.Lock()
						n.refusals++
						n.mu.Unlock()
					}
				} else if len(mine) > 0 {
					id := mine[0]
					mine = mine[1:]
					n.setAlive(id, false)
					ending = append(ending, id)
				}
				ending = slices.DeleteFunc(ending, n.stopSandbox)
				quiet.RUnlock()
				time.Sleep(time.Duration(rnd.IntN(20)) * time.Millisecond)
			}
		})
	}
	rnd := rand.New(rand.NewPCG(seed, 100))
	outages, crashes := 0, 0
	for ctx.Err() == nil {
		time.Sleep(time.Duration(rnd.IntN(300)) * time.Millisecond)
		switch rnd.IntN(6) {
		case 0, 1:
			outages++
			still := rnd.IntN(3) == 0
			if still {
				quiet.Lock()
			}
			if rnd.IntN(2) == 0 {
				n.tun.set(true)
			} else {
				n.slow.Store(true)
				time.Sleep(50 * time.Millisecond)
				n.tun.down.Store(true) // answers on the way arrive
			}
			time.Sleep(time.Duration(rnd.IntN(60)) * time.Millisecond) // until it is noticed
			n.offline.Store(true)
			n.slow.Store(false)
			time.Sleep(time.Duration(rnd.IntN(200)) * time.Millisecond)
			n.collectGarbage(func(string) bool { return rnd.IntN(3) == 0 }) // also of those that run
			if rnd.IntN(3) == 0 {
				crashes++
				n.crash()
				n.start()
			}
			time.Sleep(time.Duration(rnd.IntN(300)) * time.Millisecond)
			n.tun.set(false)
			n.offline.Store(false)
			if still {
				quiet.Unlock()
			}
		case 2:
			crashes++
			n.crash()
			n.start()
		case 3:
			n.lose.Store(true)
			time.Sleep(time.Duration(rnd.IntN(100)) * time.Millisecond)
			n.lose.Store(false)
		case 4: // what is left of failed starts
			n.collectGarbage(func(id string) bool { return n.isGone(id) && rnd.IntN(2) == 0 })
		}
	}
	workers.Wait()

	n.do(http.MethodGet, block, nil) // brings the credentials
	c := n.cur.Load().cache
	waitFor(t, 30*time.Second, "the delivery", func() bool {
		c.local.mu.Lock()
		defer c.local.mu.Unlock()
		return !slices.ContainsFunc(slices.Collect(maps.Values(c.local.kept)), (*kept).local)
	})
	if aside, _ := c.LocalWrites(time.Now()); len(aside) > 0 {
		t.Errorf("set aside: %+v", aside)
	}
	n.collectGarbage(n.isGone)
	_, b := n.onCore(http.MethodGet, block, nil)
	has := map[int64]string{}
	for id, a := range allocations(b) {
		has[a] = id
	}
	if !maps.Equal(has, n.inUse) {
		t.Errorf("the core has %v, the node %v", has, n.inUse)
	}
	t.Logf("%d sandboxes started, %d did not; %d outages, %d crashes", n.started, n.refusals, outages, crashes)
	if n.started < 20 {
		t.Error("too few to tell anything")
	}
}

// What the apiserver itself says to versions and UIDs from an outage.
func TestLocalVersionsAreRefused(t *testing.T) {
	n := newNode(t)
	_, w := n.onCore(http.MethodPost, widgets, widget("w1", mine))
	old := w.DeepCopy()
	old.SetResourceVersion(strconv.FormatUint(localRV+1, 10))
	if code, _ := n.onCore(http.MethodPut, widgets+"/w1", old); code != http.StatusConflict {
		t.Error("an update with a version from an outage:", code)
	}
	for _, p := range []jsonObj{{"uid": "3e1c5c1c-0000-4000-8000-000000000000"}, {"resourceVersion": old.GetResourceVersion()}} {
		if code, _ := n.onCore(http.MethodDelete, widgets+"/w1", jsonObj{"kind": "DeleteOptions", "apiVersion": "v1", "preconditions": p}); code != http.StatusConflict {
			t.Errorf("a deletion with %v: %d", p, code)
		}
	}
}
