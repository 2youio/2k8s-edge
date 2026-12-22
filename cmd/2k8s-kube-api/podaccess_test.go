package main

import (
	"context"
	"crypto/tls"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	"github.com/2youio/2k8s-edge/internal/agent"
	"github.com/2youio/2k8s-edge/internal/apitest"
	"github.com/2youio/2k8s-edge/internal/kubeapi/serving"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

const (
	apiService = "https://10.96.0.1:443"
	rootCAName = "kube-root-ca.crt"
)

// withAPIService gives the cluster kubernetes.default and its CA, and lets the kubelet read
// what its pods need.
func (e *edge) withAPIService() {
	e.t.Helper()
	meta := metav1.ObjectMeta{Namespace: "default", Name: "kubernetes", Labels: map[string]string{discoveryv1.LabelServiceName: "kubernetes"}}
	e.api.Put(&corev1.Service{ObjectMeta: meta, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.1", ClusterIPs: []string{"10.96.0.1"}}})
	e.api.Put(&discoveryv1.EndpointSlice{ObjectMeta: meta, AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"192.0.2.1"}}},
		Ports:     []discoveryv1.EndpointPort{{Name: ptr.To("https"), Port: ptr.To[int32](6443)}}})
	e.api.Put(e.rootCA("kube-system"))
	e.api.Change(func() { e.api.Authorize = nil })
	conf := agent.KubeletConfigFile(e.agentDir())
	if err := os.MkdirAll(filepath.Dir(conf), 0o755); err != nil {
		e.t.Fatal(err)
	}
	tunneltest.Write(e.t, filepath.Dir(conf), filepath.Base(conf), []byte("clusterDomain: example.internal\n"))
}

func (e *edge) rootCA(namespace string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: rootCAName},
		Data: map[string]string{"ca.crt": string(e.clusterCA.PEM)}}
}

// kubelet is a client as the kubelet, in an encoding.
func (e *edge) kubelet(contentType string) *kubernetes.Clientset {
	e.t.Helper()
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: "https://" + e.addr, ContentConfig: rest.ContentConfig{ContentType: contentType},
		TLSClientConfig: rest.TLSClientConfig{CAFile: filepath.Join(e.pkiDir(), serving.LocalCAFile), CertFile: e.kubeletCert(), KeyFile: e.kubeletCert()}})
	if err != nil {
		e.t.Fatal(err)
	}
	return cs
}

// mount reads what the kubelet reads for a pod, and returns the file with the pod's ca.crt.
func (e *edge) mount() string {
	e.t.Helper()
	k := e.kubelet(runtime.ContentTypeProtobuf).CoreV1()
	if _, err := k.Services("").List(e.t.Context(), metav1.ListOptions{FieldSelector: "spec.clusterIP!=None"}); err != nil {
		e.t.Fatal(err)
	}
	cm, err := k.ConfigMaps("kube-system").Get(e.t.Context(), rootCAName, metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	return tunneltest.Write(e.t, e.t.TempDir(), "ca.crt", []byte(cm.Data["ca.crt"]))
}

// pod is a client with what client-go's in-cluster config has. What kube-proxy does is in Dial.
func (e *edge) pod(caFile string) *kubernetes.Clientset {
	e.t.Helper()
	return e.inCluster(&rest.Config{TLSClientConfig: rest.TLSClientConfig{CAFile: caFile},
		BearerTokenFile: tunneltest.Write(e.t, e.t.TempDir(), "token", []byte(saToken))})
}

func (e *edge) inCluster(cfg *rest.Config) *kubernetes.Clientset {
	e.t.Helper()
	cfg.Host = apiService
	cfg.Dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", e.podAddr)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	return cs
}

func TestPodsUseInClusterConfig(t *testing.T) {
	e := newEdge(t)
	e.join()
	e.withAPIService()
	stop := e.start()
	ctx := t.Context()
	caFile := e.mount()
	list := func(cs *kubernetes.Clientset) error {
		_, err := cs.CoreV1().ConfigMaps("kube-system").List(ctx, metav1.ListOptions{})
		return err
	}
	pod := e.pod(caFile)
	tunneltest.Eventually(t, func() bool { return list(pod) == nil })
	if got := e.upstream("configmaps"); count(got, "list "+saUser+" "+saToken) == 0 {
		t.Errorf("the apiserver does not see the pod's ServiceAccount: %q", got)
	}

	roots, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatal(err)
	}
	dial := func(name string) error {
		pool := e.clusterCA.Pool()
		pool.AppendCertsFromPEM(roots)
		c, err := tls.Dial("tcp", e.podAddr, &tls.Config{RootCAs: pool, ServerName: name})
		if err == nil {
			c.Close()
		}
		return err
	}
	for _, name := range []string{"10.96.0.1", "kubernetes", "kubernetes.default", "kubernetes.default.svc", "kubernetes.default.svc.example.internal"} {
		if err := dial(name); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if dial("kubernetes.default.svc.other") == nil || dial("10.96.0.2") == nil {
		t.Error("the certificate is good for more")
	}

	// On the core, and on another node, nobody has this node's CA.
	if err := list(e.pod(tunneltest.Write(t, t.TempDir(), "ca.crt", e.clusterCA.PEM))); err == nil || !strings.Contains(err.Error(), "unknown authority") {
		t.Errorf("who trusts only the cluster's CA: %v", err)
	}
	asKubelet := e.inCluster(&rest.Config{TLSClientConfig: rest.TLSClientConfig{CAFile: caFile, CertFile: e.kubeletCert(), KeyFile: e.kubeletCert()}})
	if err := list(asKubelet); !apierrors.IsUnauthorized(err) {
		t.Errorf("the kubelet's certificate among pods: %v", err)
	}

	stop()
	e.stopHub()
	e.start()
	tunneltest.Eventually(t, func() bool { return list(pod) == nil })
}

// The kubelet sees the node's CA beside the cluster's however it reads, nobody else does, and the
// cluster never gets it. A pod from before gets it too.
func TestRootCAOfTheNodesPods(t *testing.T) {
	for _, contentType := range []string{runtime.ContentTypeJSON, runtime.ContentTypeProtobuf} {
		t.Run(contentType, func(t *testing.T) {
			e := newEdge(t)
			e.join()
			e.withAPIService()
			setArg(t, e.args, "-pod-listen", "")
			stop := e.start()
			ctx := t.Context()
			opts := metav1.ListOptions{FieldSelector: "metadata.name=" + rootCAName}
			kubelet := func() *kubernetes.Clientset { return e.kubelet(contentType) }
			before, err := kubelet().CoreV1().ConfigMaps("kube-system").List(ctx, opts)
			if err != nil || before.Items[0].Data["ca.crt"] != string(e.clusterCA.PEM) {
				t.Fatalf("turned off: %v %v", before, err)
			}

			stop()
			setArg(t, e.args, "-pod-listen", e.podAddr)
			e.start()
			cms := kubelet().CoreV1().ConfigMaps("kube-system")
			opts.ResourceVersion = before.ResourceVersion
			w, err := cms.Watch(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer w.Stop()
			next := func() *corev1.ConfigMap {
				t.Helper()
				select {
				case ev := <-w.ResultChan():
					if cm, ok := ev.Object.(*corev1.ConfigMap); ok && ev.Type == watch.Modified {
						return cm
					}
					t.Fatalf("event %+v", ev)
				case <-time.After(20 * time.Second):
					t.Fatal("no event")
				}
				return nil
			}
			own, err := os.ReadFile(filepath.Join(e.pkiDir(), "pods-ca.crt"))
			if err != nil {
				t.Fatal(err)
			}
			want := string(e.clusterCA.PEM) + string(own)
			if got := next(); got.Data["ca.crt"] != want {
				t.Fatalf("to the watch of before: %q", got.Data)
			}

			changed := e.rootCA("kube-system")
			changed.Data["more"] = "x"
			e.api.Put(changed)
			seen := next()
			got, err := cms.Get(ctx, rootCAName, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			all, err := cms.List(ctx, metav1.ListOptions{FieldSelector: opts.FieldSelector})
			if err != nil {
				t.Fatal(err)
			}
			var core corev1.ConfigMap
			e.api.Get(apitest.ConfigMaps, "kube-system", rootCAName, &core)
			for how, cm := range map[string]*corev1.ConfigMap{"watch": seen, "get": got, "list": &all.Items[0]} {
				if cm.Data["ca.crt"] != want || cm.Data["more"] != "x" || cm.ResourceVersion != core.ResourceVersion {
					t.Errorf("%s: %+v, in the cluster %s", how, cm, core.ResourceVersion)
				}
			}
			if pod, err := e.client(saToken, nil).CoreV1().ConfigMaps("kube-system").Get(ctx, rootCAName, metav1.GetOptions{}); err != nil || pod.Data["ca.crt"] != string(e.clusterCA.PEM) {
				t.Errorf("a pod reads %v %v", pod, err)
			}

			got.Labels = map[string]string{"a": "b"}
			if _, err := cms.Update(ctx, got, metav1.UpdateOptions{}); !apierrors.IsForbidden(err) {
				t.Errorf("an update with the node's CA: %v", err)
			}
			if _, err := e.pod(e.mount()).CoreV1().ConfigMaps("default").Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "copy"},
				Data: map[string]string{"bundle": want}}, metav1.CreateOptions{}); !apierrors.IsForbidden(err) {
				t.Errorf("a pod's copy of its ca.crt: %v", err)
			}
			if slices.ContainsFunc(e.api.Requests(), func(r apitest.Request) bool {
				return r.Resource == "configmaps" && (r.Verb == "update" || r.Verb == "create")
			}) {
				t.Error("a write with the node's CA went upstream")
			}
		})
	}
}
