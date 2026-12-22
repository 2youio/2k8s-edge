package main

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// What only the cluster's owner can know has no default; the error names it.
func TestSettings(t *testing.T) {
	hub := func(args ...string) error {
		return run(t.Context(), append([]string{"-name", "a", "-tunnel-names", "hub"}, args...))
	}
	redirect := func(args ...string) error { return runRedirect(t.Context(), args) }
	virtual := []string{"-apiserver", "x:1", "-virtual-node-cidr", "198.18.0.0/16"}
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"no apiserver":        {hub(), "--apiserver"},
		"two ways":            {hub(append(virtual, "-egress-socket", "/x")...), "set one"},
		"no port":             {hub(append(virtual, "-virtual-port", "0")...), "port"},
		"not a port":          {hub(append(virtual, "-virtual-port", "1x")...), "virtual-port"},
		"not a range":         {hub("-virtual-node-cidr", "198.18.0.1/16"), "not an IPv4 range"},
		"redirect of nothing": {redirect(), "--virtual-node-cidr"},
		"redirect, no port":   {redirect("-virtual-node-cidr", "198.18.0.0/16", "-virtual-port", "0"), "port"},
		"redirect, flag":      {redirect("-x"), "-x"},
	} {
		if c.err == nil || !strings.Contains(c.err.Error(), c.want) {
			t.Errorf("%s: %v", name, c.err)
		}
	}
}

func TestClientCAs(t *testing.T) {
	if _, err := clientCAs(t.Context(), fake.NewClientset(), ""); err == nil || !strings.Contains(err.Error(), "--client-ca") {
		t.Errorf("no ConfigMap: %v", err)
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "extension-apiserver-authentication"}}
	if _, err := clientCAs(t.Context(), fake.NewClientset(cm), ""); err == nil || !strings.Contains(err.Error(), "--client-ca") {
		t.Errorf("no CA in it: %v", err)
	}
}
