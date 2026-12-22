package castore

import (
	"bytes"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/2youio/2k8s-edge/internal/pki"
)

func newStore() *Store {
	return &Store{Client: fake.NewClientset(), Namespace: "2k8s-edge", Name: HubCA}
}

func (s *Store) must(t *testing.T) *pki.CA {
	t.Helper()
	ca, err := s.CA(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

func TestHubsShareOneCA(t *testing.T) {
	s := newStore()
	cas := make([]*pki.CA, 8)
	var wg sync.WaitGroup
	for i := range cas {
		wg.Go(func() { cas[i], _ = s.CA(t.Context()) })
	}
	wg.Wait()
	for _, ca := range cas {
		if ca == nil || !ca.Cert.Equal(cas[0].Cert) {
			t.Fatal("not the same CA")
		}
	}
	if !s.must(t).Cert.Equal(cas[0].Cert) {
		t.Fatal("another CA later")
	}
}

func TestPublished(t *testing.T) {
	ca, err := pki.NewCA("a", pki.AnyName)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.NewLeaf(pki.Leaf{CommonName: "a"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		data string
		ok   bool
	}{"CA": {string(pki.EncodeCerts(ca.Cert)), true}, "empty": {}, "garbage": {data: "garbage"}, "leaf": {data: string(pki.EncodeCerts(leaf.Leaf))}} {
		client := fake.NewClientset(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: HubCA}, Data: map[string]string{CertKey: c.data}})
		if b, err := Published(t.Context(), client, "a", HubCA); (err == nil) != c.ok || string(b) != c.data && c.ok {
			t.Errorf("%s: %q, %v", name, b, err)
		}
	}
}

func TestRenewsInPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStore()
		first := s.must(t)
		time.Sleep(pki.CATTL * 7 / 10)
		second := s.must(t)
		if second.Cert.Equal(first.Cert) || !bytes.Equal(second.Cert.RawSubjectPublicKeyInfo, first.Cert.RawSubjectPublicKeyInfo) {
			t.Fatal("not renewed with the same key")
		}
		if !s.must(t).Cert.Equal(second.Cert) {
			t.Fatal("not stored")
		}
	})
}

// A Secret that is damaged is not replaced: every edge trusts what was in it.
func TestDamagedSecret(t *testing.T) {
	s := newStore()
	_, err := s.Client.CoreV1().Secrets(s.Namespace).Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: s.Name}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CA(t.Context()); err == nil {
		t.Fatal("no error")
	}
}

func TestPublish(t *testing.T) {
	s := newStore()
	for range 2 {
		ca, err := pki.NewCA("ca", pki.AnyName)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := s.publish(t.Context(), ca, "kube-system"); err != nil {
				t.Fatal(err)
			}
			cm, err := s.Client.CoreV1().ConfigMaps("kube-system").Get(t.Context(), HubCA, metav1.GetOptions{})
			if err != nil || cm.Data[CertKey] != string(pki.EncodeCerts(ca.Cert)) {
				t.Fatalf("%v %v", cm, err)
			}
		}
	}
	writes := 0
	for _, a := range s.Client.(*fake.Clientset).Actions() {
		if a.GetVerb() != "get" {
			writes++
		}
	}
	if writes != 2 {
		t.Errorf("%d writes for two CAs", writes)
	}
}
