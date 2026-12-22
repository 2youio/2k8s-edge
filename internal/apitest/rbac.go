package apitest

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"slices"
	"sync"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
)

// Grants are what the RBAC objects of a manifest allow one subject, and which of it was used.
type Grants struct {
	mu   sync.Mutex
	used map[grant]bool
}

// grant is one verb on one resource; an empty namespace or name stands for all.
type grant struct{ verb, group, resource, namespace, name string }

func (g grant) String() string {
	s := g.verb + " " + g.resource + "." + g.group
	if g.namespace != "" {
		s += " in " + g.namespace
	}
	if g.name != "" {
		s += " named " + g.name
	}
	return s
}

// Decode returns the objects of a manifest.
func Decode(t testing.TB, path string) []runtime.Object {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return DecodeBytes(t, path, data)
}

// DecodeBytes returns the objects of a manifest with this name.
func DecodeBytes(t testing.TB, name string, data []byte) []runtime.Object {
	t.Helper()
	var out []runtime.Object
	for r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data))); ; {
		doc, err := r.Read()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		// Strict, for a misspelt field to be an error.
		obj, _, err := strict.Decode(doc, nil, nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out = append(out, obj)
	}
}

// LoadGrants reads what the roles bound to a subject in a manifest allow.
func LoadGrants(t testing.TB, path string, subject rbacv1.Subject) *Grants {
	t.Helper()
	g := &Grants{used: map[grant]bool{}}
	objs := append(Decode(t, path), defaultRoles()...)
	bind := func(namespace string, ref rbacv1.RoleRef, subjects []rbacv1.Subject) {
		if !slices.Contains(subjects, subject) {
			return
		}
		found := false
		for _, o := range objs {
			switch r := o.(type) {
			case *rbacv1.ClusterRole:
				if ref.Kind == "ClusterRole" && ref.Name == r.Name {
					g.add(namespace, r.Rules)
					found = true
				}
			case *rbacv1.Role:
				if ref.Kind == "Role" && ref.Name == r.Name && namespace == r.Namespace {
					g.add(namespace, r.Rules)
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("%s: no %s %s", path, ref.Kind, ref.Name)
		}
	}
	for _, o := range objs {
		switch b := o.(type) {
		case *rbacv1.ClusterRoleBinding:
			bind("", b.RoleRef, b.Subjects)
		case *rbacv1.RoleBinding:
			bind(b.Namespace, b.RoleRef, b.Subjects)
		}
	}
	if len(g.used) == 0 {
		t.Fatalf("%s grants %s nothing", path, subject.Name)
	}
	return g
}

// defaultRoles are the apiserver's own roles that the manifests bind, with what they are bound for.
func defaultRoles() []runtime.Object {
	role := func(name, resource string, verbs ...string) runtime.Object {
		return &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name},
			Rules: []rbacv1.PolicyRule{{APIGroups: []string{"certificates.k8s.io"}, Resources: []string{resource}, Verbs: verbs}}}
	}
	const csrs = "certificatesigningrequests"
	return []runtime.Object{
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceSystem, Name: "extension-apiserver-authentication-reader"},
			Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{"extension-apiserver-authentication"}, Verbs: []string{"get"}}}},
		role("system:node-bootstrapper", csrs, "create", "get", "list", "watch"),
		role("system:certificates.k8s.io:"+csrs+":nodeclient", csrs+"/nodeclient", "create"),
		role("system:certificates.k8s.io:"+csrs+":selfnodeclient", csrs+"/selfnodeclient", "create"),
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "system:service-account-issuer-discovery"}, Rules: []rbacv1.PolicyRule{
			{NonResourceURLs: []string{"/.well-known/openid-configuration", "/.well-known/openid-configuration/", "/openid/v1/jwks", "/openid/v1/jwks/"}, Verbs: []string{"get"}}}},
	}
}

func (g *Grants) add(namespace string, rules []rbacv1.PolicyRule) {
	for _, r := range rules {
		names := r.ResourceNames
		if len(names) == 0 {
			names = []string{""}
		}
		for _, verb := range r.Verbs {
			for _, group := range r.APIGroups {
				for _, res := range r.Resources {
					for _, name := range names {
						g.used[grant{verb, group, res, namespace, name}] = false
					}
				}
			}
		}
	}
}

// Allow is a Server's Authorize; it notes the grants that a request uses.
func (g *Grants) Allow(r Request) bool {
	if r.Subresource != "" {
		r.Resource += "/" + r.Subresource
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	allowed := false
	for _, ns := range []string{"", r.Namespace} {
		for _, name := range []string{"", r.Name} {
			k := grant{r.Verb, r.Group, r.Resource, ns, name}
			if _, ok := g.used[k]; ok {
				g.used[k], allowed = true, true
			}
		}
	}
	return allowed
}

// Unused returns the grants that no request has used.
func (g *Grants) Unused() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for k, used := range g.used {
		if !used {
			out = append(out, k.String())
		}
	}
	slices.Sort(out)
	return out
}

var strict = func() runtime.Decoder {
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(apiextensionsv1.AddToScheme(s))
	return serializer.NewCodecFactory(s, serializer.EnableStrict).UniversalDeserializer()
}()
