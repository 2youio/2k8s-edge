package main

import (
	"context"
	"crypto/tls"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	typedcertv1 "k8s.io/client-go/kubernetes/typed/certificates/v1"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	"github.com/2youio/2k8s-edge/internal/agent"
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

// kubelet is a client as the kubelet.
func (e *edge) kubelet() *kubernetes.Clientset {
	e.t.Helper()
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: "https://" + e.addr, ContentConfig: rest.ContentConfig{ContentType: runtime.ContentTypeProtobuf},
		TLSClientConfig: rest.TLSClientConfig{CAFile: filepath.Join(e.pkiDir(), serving.LocalCAFile), CertFile: e.kubeletCert(), KeyFile: e.kubeletCert()}})
	if err != nil {
		e.t.Fatal(err)
	}
	return cs
}

// mount reads what the kubelet reads for a pod, and returns the file with the pod's ca.crt.
func (e *edge) mount() string {
	e.t.Helper()
	k := e.kubelet().CoreV1()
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

// signs approves what nodes ask for, as 2k8s-hub does, and signs it with ca, as the cluster does.
// It returns the requests.
func (e *edge) signs(ca *tunneltest.CA) typedcertv1.CertificateSigningRequestInterface {
	e.t.Helper()
	const token = "approver"
	e.api.Change(func() { e.api.Users[token] = authnv1.UserInfo{Username: "approver"} })
	client, err := kubernetes.NewForConfig(&rest.Config{Host: e.apiserver.URL, BearerToken: token, TLSClientConfig: rest.TLSClientConfig{Insecure: true}})
	if err != nil {
		e.t.Fatal(err)
	}
	csrs := client.CertificatesV1().CertificateSigningRequests()
	tunneltest.Run(e.t, func(ctx context.Context) error { return e.api.ControllerManager(ctx, ca) })
	tunneltest.Run(e.t, func(ctx context.Context) error {
		wait.UntilWithContext(ctx, func(ctx context.Context) {
			list, err := csrs.List(ctx, metav1.ListOptions{})
			if err != nil {
				return
			}
			for _, r := range list.Items {
				if r.Spec.SignerName == certv1.KubeletServingSignerName && len(r.Status.Conditions) == 0 {
					r.Status.Conditions = []certv1.CertificateSigningRequestCondition{{Type: certv1.CertificateApproved, Status: corev1.ConditionTrue}}
					_, _ = csrs.UpdateApproval(ctx, r.Name, &r, metav1.UpdateOptions{})
				}
			}
		}, 50*time.Millisecond)
		return nil
	})
	return csrs
}

func TestPodsUseInClusterConfig(t *testing.T) {
	e := newEdge(t)
	e.join()
	e.withAPIService()
	stop := e.start()
	ctx := t.Context()
	caFile := e.mount()
	roots, err := os.ReadFile(caFile)
	if err != nil || string(roots) != string(e.clusterCA.PEM) {
		t.Fatalf("ca.crt is not the cluster's: %v", err)
	}
	list := func(cs *kubernetes.Clientset) error {
		_, err := cs.CoreV1().ConfigMaps("kube-system").List(ctx, metav1.ListOptions{})
		return err
	}
	dial := func(name string) error {
		c, err := tls.Dial("tcp", e.podAddr, &tls.Config{RootCAs: e.clusterCA.Pool(), ServerName: name})
		if err == nil {
			c.Close()
		}
		return err
	}
	pod := e.pod(caFile)

	// Nobody has signed yet: no other certificate stands in, for a client that takes any either.
	tunneltest.Eventually(t, func() bool {
		err := list(pod)
		return err != nil && strings.Contains(err.Error(), "tls: internal error")
	})
	if c, err := tls.Dial("tcp", e.podAddr, &tls.Config{InsecureSkipVerify: true}); err == nil {
		c.Close()
		t.Error("something is served without a certificate of the cluster")
	}

	e.signs(e.clusterCA)
	tunneltest.EventuallyWithin(t, time.Minute, func() bool { return list(pod) == nil })
	if got := e.upstream("configmaps"); count(got, "list "+saUser+" "+saToken) == 0 {
		t.Errorf("the apiserver does not see the pod's ServiceAccount: %q", got)
	}
	for _, name := range []string{"10.96.0.1", "kubernetes", "kubernetes.default", "kubernetes.default.svc", "kubernetes.default.svc.example.internal"} {
		if err := dial(name); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if dial("kubernetes.default.svc.other") == nil || dial("10.96.0.2") == nil {
		t.Error("the certificate is good for more")
	}
	asKubelet := e.inCluster(&rest.Config{TLSClientConfig: rest.TLSClientConfig{CAFile: caFile, CertFile: e.kubeletCert(), KeyFile: e.kubeletCert()}})
	if err := list(asKubelet); !apierrors.IsUnauthorized(err) {
		t.Errorf("the kubelet's certificate among pods: %v", err)
	}
	if st, err := os.Stat(filepath.Join(e.pkiDir(), "pods-current.pem")); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("the file with the key: %v %v", st, err)
	}

	stop()
	e.stopHub()
	e.start()
	tunneltest.Eventually(t, func() bool { return list(pod) == nil })
}

// A cluster whose signer has another CA than pods trust.
func TestPodsGetNoCertificateOfAnotherCA(t *testing.T) {
	e := newEdge(t)
	e.join()
	e.withAPIService()
	e.start()
	caFile := e.mount()
	csrs := e.signs(tunneltest.NewCA(t, "signer"))
	tunneltest.EventuallyWithin(t, time.Minute, func() bool {
		list, err := csrs.List(t.Context(), metav1.ListOptions{})
		signed := 0
		for i := range list.Items {
			if list.Items[i].Spec.SignerName == certv1.KubeletServingSignerName && len(list.Items[i].Status.Certificate) > 0 {
				signed++
			}
		}
		return err == nil && signed > 0
	})
	time.Sleep(time.Second)
	_, err := e.pod(caFile).CoreV1().ConfigMaps("kube-system").List(t.Context(), metav1.ListOptions{})
	if err == nil || !strings.Contains(err.Error(), "tls: internal error") {
		t.Errorf("got %v", err)
	}
}
