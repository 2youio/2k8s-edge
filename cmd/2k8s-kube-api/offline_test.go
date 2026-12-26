package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/2youio/2k8s-edge/internal/apitest"
	"github.com/2youio/2k8s-edge/internal/kubeapi/satoken"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

// tokens serves nodes the issuer's documents and tokens of the ServiceAccount saUser, and
// leaves all else to next.
func (e *edge) tokens(next http.Handler) http.Handler {
	mux := http.NewServeMux()
	node := func(pattern string, answer func(*http.Request) any) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if len(r.TLS.PeerCertificates) == 0 {
				http.Error(w, "not a node", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusCreated)
			}
			_ = json.NewEncoder(w).Encode(answer(r))
		})
	}
	node("GET "+satoken.ConfigPath, func(*http.Request) any { return json.RawMessage(e.issuer.Config()) })
	node("GET "+satoken.KeysPath, func(*http.Request) any { return json.RawMessage(e.issuer.Keys()) })
	node("POST /api/v1/namespaces/kube-system/serviceaccounts/kube-proxy-edge/token", func(r *http.Request) any {
		var tr authnv1.TokenRequest
		_ = json.NewDecoder(r.Body).Decode(&tr)
		tr.TypeMeta = metav1.TypeMeta{APIVersion: "authentication.k8s.io/v1", Kind: "TokenRequest"}
		tr.Status = authnv1.TokenRequestStatus{Token: e.podToken, ExpirationTimestamp: metav1.NewTime(time.Now().Add(time.Hour))}
		return tr
	})
	mux.Handle("/", next)
	return mux
}

// The node reboots while there is no way to the core.
func TestStartsWithoutTheCore(t *testing.T) {
	e := newEdge(t)
	kubeletCert := e.join()
	e.api.Put(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "a"}})
	e.api.Put(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "p"}, Spec: corev1.PodSpec{NodeName: "edge-1"}})
	var p corev1.Pod
	e.api.Get(corev1.SchemeGroupVersion.WithResource("pods"), "kube-system", "p", &p)
	e.podToken = e.issuer.Token(saUser, time.Now().Add(365*24*time.Hour))
	e.api.Change(func() {
		e.api.Users[e.podToken] = authnv1.UserInfo{Username: saUser}
		e.api.Authorize = nil // the node's pods let it read their objects
	})
	stop := e.start()
	ctx := t.Context()

	request := &authnv1.TokenRequest{Spec: authnv1.TokenRequestSpec{ExpirationSeconds: ptr.To[int64](3607),
		BoundObjectRef: &authnv1.BoundObjectReference{APIVersion: "v1", Kind: "Pod", Name: "p", UID: p.UID}}}
	token := func() (string, error) {
		tr, err := e.client("", &kubeletCert).CoreV1().ServiceAccounts("kube-system").CreateToken(ctx, "kube-proxy-edge", request, metav1.CreateOptions{})
		if err != nil {
			return "", err
		}
		return tr.Status.Token, nil
	}
	reads := func(tok string) {
		t.Helper()
		kubelet := e.client("", &kubeletCert).CoreV1()
		if n, err := kubelet.Nodes().Get(ctx, "edge-1", metav1.GetOptions{}); err != nil || n.Name != "edge-1" {
			t.Fatalf("node: %v", err)
		}
		if l, err := kubelet.Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=edge-1"}); err != nil || len(l.Items) != 1 {
			t.Fatalf("pods: %v %v", l, err)
		}
		if l, err := e.client(tok, nil).CoreV1().ConfigMaps("kube-system").List(ctx, metav1.ListOptions{}); err != nil || len(l.Items) != 1 {
			t.Fatalf("configmaps: %v %v", l, err)
		}
		// calico-node starts if it is told that there is none.
		if _, err := e.client(tok, nil).CoreV1().ConfigMaps("kube-public").Get(ctx, "kubeadm-config", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("a configmap that does not exist: %v", err)
		}
	}
	tok, err := token()
	if err != nil {
		t.Fatal(err)
	}
	reads(tok)
	tunneltest.Eventually(t, func() bool { // the cache has stored the keys
		data, err := os.ReadFile(filepath.Join(e.dir, "cache.db"))
		return err == nil && bytes.Contains(data, []byte("serviceaccount-keys"))
	})

	stop()
	e.stopHub()
	e.start()
	reads(tok)
	reads(e.issuer.Token(saUser, time.Now().Add(time.Hour))) // of a pod that starts now
	if again, err := token(); err != nil || again != tok {
		t.Fatalf("the pod's token again: %v", err)
	}
	err = e.client("", &kubeletCert).CoreV1().RESTClient().Patch(types.MergePatchType).Resource("nodes").Name("edge-1").SubResource("status").
		Body([]byte("{}")).MaxRetries(0).Do(ctx).Error()
	if !apierrors.IsServiceUnavailable(err) {
		t.Fatalf("a write: %v", err)
	}
}

// Only ServiceAccounts may read the issuer's keys by default.
func TestNodesMayReadTheKeys(t *testing.T) {
	want := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "system:service-account-issuer-discovery"}
	for _, o := range apitest.Decode(t, "../../deploy/node/rbac.yaml") {
		if b, ok := o.(*rbacv1.ClusterRoleBinding); ok && b.RoleRef == want &&
			slices.Contains(b.Subjects, rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: rbacv1.GroupKind, Name: "system:nodes"}) {
			return
		}
	}
	t.Fatalf("%s is not bound to the nodes", want.Name)
}
