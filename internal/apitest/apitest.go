// Package apitest is an in-memory kube-apiserver for tests of whole binaries: discovery, get,
// list, watch, writes and TokenReviews of a few kinds, answered in JSON.
package apitest

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	authnv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	certv1 "k8s.io/api/certificates/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/endpoints/request"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodegroup"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

var scheme = nodes.Scheme()

// Resources for Get.
var (
	Nodes  = corev1.SchemeGroupVersion.WithResource("nodes")
	Leases = coordinationv1.SchemeGroupVersion.WithResource("leases")

	Secrets    = corev1.SchemeGroupVersion.WithResource("secrets")
	ConfigMaps = corev1.SchemeGroupVersion.WithResource("configmaps")
	Pods       = corev1.SchemeGroupVersion.WithResource("pods")
	Jobs       = batchv1.SchemeGroupVersion.WithResource("jobs")
	CSRs       = certv1.SchemeGroupVersion.WithResource("certificatesigningrequests")
)

// KubeEdge is an API group that a new Server does not serve.
var KubeEdge = nodegroup.Resource.Group

type resource struct {
	schema.GroupVersionResource
	kind       string
	namespaced bool
}

var resources = []resource{
	{Nodes, "Node", false},
	{gvr("", "v1", "namespaces"), "Namespace", false},
	{gvr("", "v1", "serviceaccounts"), "ServiceAccount", true},
	{Pods, "Pod", true},
	{gvr("", "v1", "services"), "Service", true},
	{gvr("", "v1", "podtemplates"), "PodTemplate", true},
	{ConfigMaps, "ConfigMap", true},
	{Secrets, "Secret", true},
	{gvr("", "v1", "events"), "Event", true},
	{gvr("events.k8s.io", "v1", "events"), "Event", true},
	{Leases, "Lease", true},
	{gvr("discovery.k8s.io", "v1", "endpointslices"), "EndpointSlice", true},
	{gvr("authentication.k8s.io", "v1", "tokenreviews"), "TokenReview", false},
	{gvr("apps", "v1", "deployments"), "Deployment", true},
	{gvr("apps", "v1", "daemonsets"), "DaemonSet", true},
	{Jobs, "Job", true},
	{gvr("rbac.authorization.k8s.io", "v1", "clusterrolebindings"), "ClusterRoleBinding", false},
	{gvr("rbac.authorization.k8s.io", "v1", "rolebindings"), "RoleBinding", true},
	{gvr("admissionregistration.k8s.io", "v1", "validatingwebhookconfigurations"), "ValidatingWebhookConfiguration", false},
	{gvr("admissionregistration.k8s.io", "v1", "mutatingwebhookconfigurations"), "MutatingWebhookConfiguration", false},
	{gvr("apiregistration.k8s.io", "v1", "apiservices"), "APIService", false},
	{gvr("apiextensions.k8s.io", "v1", "customresourcedefinitions"), "CustomResourceDefinition", false},
	{gvr("policy", "v1", "poddisruptionbudgets"), "PodDisruptionBudget", true},
	{gvr("scheduling.k8s.io", "v1", "priorityclasses"), "PriorityClass", false},
	{gvr("authorization.k8s.io", "v1", "selfsubjectaccessreviews"), "SelfSubjectAccessReview", false},
	{CSRs, "CertificateSigningRequest", false},
	{gvr("crd.projectcalico.org", "v1", "ippools"), "IPPool", false},
	{nodegroup.Resource, "NodeGroup", false},
	{gvr("reliablesyncs.kubeedge.io", "v1alpha1", "clusterobjectsyncs"), "ClusterObjectSync", false},
	{edgev1.SchemeGroupVersion.WithResource("sites"), "Site", false},
	{edgev1.SchemeGroupVersion.WithResource("edgenodeupgrades"), "EdgeNodeUpgrade", false},
}

func gvr(g, v, r string) schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: g, Version: v, Resource: r}
}

// Request is a request the server got.
type Request struct {
	// User is who sent it, Token the bearer token it came with, if any.
	User, Token string
	Groups      []string
	// Verb is as RBAC has it; the resource's fields are empty for a path that names none.
	Verb, Path, Group, Resource, Subresource, Namespace, Name string
}

func (r Request) String() string {
	res := r.Resource
	if r.Subresource != "" {
		res += "/" + r.Subresource
	}
	return fmt.Sprintf("%s: %s %s.%s %s/%s", r.User, r.Verb, res, r.Group, r.Namespace, r.Name)
}

// Write is a request with what it writes: no Object for a delete, no Old for a create.
type Write struct {
	Request
	Resource    schema.GroupVersionResource
	Object, Old *unstructured.Unstructured
	// Get returns an object of the server, or nil.
	Get func(res schema.GroupVersionResource, namespace, name string) *unstructured.Unstructured
}

// admit asks Admit; s.mu is held.
func (s *Server) admit(res resource, req Request, obj, old *unstructured.Unstructured) error {
	if s.Admit == nil {
		return nil
	}
	err := s.Admit(Write{Request: req, Resource: res.GroupVersionResource, Object: obj, Old: old,
		Get: func(res schema.GroupVersionResource, namespace, name string) *unstructured.Unstructured {
			return s.objs[res][namespace+"/"+name]
		}})
	if _, ok := errors.AsType[*apierrors.StatusError](err); err != nil && !ok {
		return apierrors.NewForbidden(res.GroupResource(), req.Name, err)
	}
	return err
}

type event struct {
	resource schema.GroupVersionResource
	typ      watch.EventType
	obj      *unstructured.Unstructured
}

// Server is the apiserver's http.Handler. A client is the user of its bearer token, or the
// common name of its client certificate.
type Server struct {
	// Users are the accepted bearer tokens' users. Set it before use, or in Change.
	Users map[string]authnv1.UserInfo
	// Authorize, if set, may refuse requests for resources. Set it before use, or in Change.
	Authorize func(Request) bool
	// Admit, if set, may refuse writes that are authorized: as forbidden, or with the StatusError that
	// it returns. Set it before use, or in Change.
	Admit func(Write) error

	mu       sync.Mutex
	absent   map[string]bool // API groups not served
	objs     map[schema.GroupVersionResource]map[string]*unstructured.Unstructured
	log      []event // the resourceVersion of an event is its place in it, from 1
	changed  chan struct{}
	requests []Request
}

// New returns an empty Server.
func New() *Server {
	return &Server{Users: map[string]authnv1.UserInfo{}, absent: map[string]bool{KubeEdge: true}, changed: make(chan struct{}),
		objs: map[schema.GroupVersionResource]map[string]*unstructured.Unstructured{}}
}

// Change runs f, which may set the fields of the running server.
func (s *Server) Change(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

// Serve makes the server serve an API group or not, as when its CRDs come and go.
func (s *Server) Serve(group string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.absent[group] = !on
}

// Requests returns the requests so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// Put creates or replaces an object, whatever its resourceVersion.
func (s *Server) Put(obj runtime.Object) {
	u, err := toUnstructured(obj)
	if err != nil {
		panic(err)
	}
	if u.GetKind() == "" {
		gvk, err := apiutil.GVKForObject(obj, scheme)
		if err != nil {
			panic(err)
		}
		u.SetGroupVersionKind(gvk)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(resources, func(r resource) bool {
		return r.kind == u.GetKind() && r.GroupVersion().String() == u.GetAPIVersion()
	})
	s.store(resources[i].GroupVersionResource, u)
}

// Get reads an object into obj; it reports whether there is one.
func (s *Server) Get(res schema.GroupVersionResource, namespace, name string, obj any) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.objs[res][namespace+"/"+name]
	if u == nil {
		return false
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, obj); err != nil {
		panic(err)
	}
	return true
}

// List reads all objects of a resource.
func List[T any](s *Server, res schema.GroupVersionResource) []T {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []T
	for _, k := range slices.Sorted(maps.Keys(s.objs[res])) {
		obj := new(T)
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(s.objs[res][k].Object, obj); err != nil {
			panic(err)
		}
		out = append(out, *obj)
	}
	return out
}

// Edit changes an object that is there, between two requests of others; it reports whether it is there.
func Edit[T any](s *Server, res schema.GroupVersionResource, namespace, name string, f func(*T)) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.objs[res][namespace+"/"+name]
	if u == nil {
		return false
	}
	obj := new(T)
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, obj); err != nil {
		panic(err)
	}
	f(obj)
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		panic(err)
	}
	next := &unstructured.Unstructured{Object: m}
	next.SetGroupVersionKind(u.GroupVersionKind())
	next.SetResourceVersion(u.GetResourceVersion())
	if !equality.Semantic.DeepEqual(u.Object, next.Object) {
		s.store(res, next)
	}
	return true
}

// Delete deletes an object, if there is one.
func (s *Server) Delete(res schema.GroupVersionResource, namespace, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key := namespace + "/" + name; s.objs[res][key] != nil {
		s.remove(res, key)
	}
}

// store saves u as the next version of its object.
func (s *Server) store(res schema.GroupVersionResource, u *unstructured.Unstructured) {
	key := u.GetNamespace() + "/" + u.GetName()
	typ := watch.Added
	if old := s.objs[res][key]; old != nil {
		typ = watch.Modified
		u.SetUID(old.GetUID())
		u.SetCreationTimestamp(old.GetCreationTimestamp())
		if u.SetGeneration(old.GetGeneration()); !equality.Semantic.DeepEqual(old.Object["spec"], u.Object["spec"]) {
			u.SetGeneration(old.GetGeneration() + 1)
		}
	} else {
		u.SetUID(uuid.NewUUID())
		if made := u.GetCreationTimestamp(); made.IsZero() {
			u.SetCreationTimestamp(metav1.Now())
		}
		u.SetGeneration(1)
	}
	if s.objs[res] == nil {
		s.objs[res] = map[string]*unstructured.Unstructured{}
	}
	s.objs[res][key] = u
	s.happened(res, typ, u)
}

// TakeLease gives a Lease to "other", who holds it for two seconds and never renews it.
func (s *Server) TakeLease(namespace, name string) {
	now := metav1.NowMicro()
	s.Put(&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: coordinationv1.LeaseSpec{HolderIdentity: ptr.To("other"), LeaseDurationSeconds: ptr.To[int32](2), AcquireTime: &now, RenewTime: &now}})
}

// LeaseHolder returns who holds a Lease, "" for no one.
func (s *Server) LeaseHolder(namespace, name string) string {
	var l coordinationv1.Lease
	s.Get(Leases, namespace, name, &l)
	return ptr.Deref(l.Spec.HolderIdentity, "")
}

func (s *Server) happened(res schema.GroupVersionResource, typ watch.EventType, u *unstructured.Unstructured) {
	u.SetResourceVersion(strconv.Itoa(len(s.log) + 1))
	s.log = append(s.log, event{res, typ, u.DeepCopy()})
	close(s.changed)
	s.changed = make(chan struct{})
}

func toUnstructured(obj runtime.Object) (*unstructured.Unstructured, error) {
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	return &unstructured.Unstructured{Object: m}, err
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	req, res, isResource := parse(r)
	if r.TLS != nil && len(r.TLS.VerifiedChains) > 0 {
		req.User, req.Groups = r.TLS.PeerCertificates[0].Subject.CommonName, r.TLS.PeerCertificates[0].Subject.Organization
	}
	s.mu.Lock()
	if tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		req.Token, req.User, req.Groups = tok, s.Users[tok].Username, s.Users[tok].Groups
	}
	s.requests = append(s.requests, req)
	absent, authorize := s.absent[req.Group], s.Authorize
	s.mu.Unlock()
	switch {
	case req.User == "":
		fail(w, apierrors.NewUnauthorized("Unauthorized"))
	case !isResource:
		s.discovery(w, r)
	case absent:
		fail(w, apierrors.NewNotFound(res.GroupResource(), req.Name))
	case authorize != nil && res.kind != "SelfSubjectAccessReview" && !authorize(req): // everyone may ask that
		fail(w, apierrors.NewForbidden(res.GroupResource(), req.Name, errors.New(req.String())))
	case req.Verb == "watch":
		s.watch(w, r, res, req)
	default:
		obj, err := s.answer(r, res, req)
		if err != nil {
			fail(w, err)
			return
		}
		write(w, http.StatusOK, obj)
	}
}

var requestInfo = request.RequestInfoFactory{APIPrefixes: sets.NewString("api", "apis"), GrouplessAPIPrefixes: sets.NewString("api")}

// parse describes a request as the apiserver does for RBAC, with the resource its path names, if any.
func parse(r *http.Request) (Request, resource, bool) {
	info, err := requestInfo.NewRequestInfo(r)
	if err != nil || !info.IsResourceRequest {
		return Request{Verb: strings.ToLower(r.Method), Path: r.URL.Path}, resource{}, false
	}
	req := Request{Verb: info.Verb, Path: r.URL.Path, Group: info.APIGroup, Resource: info.Resource,
		Subresource: info.Subresource, Namespace: info.Namespace, Name: info.Name}
	gvr := gvr(info.APIGroup, info.APIVersion, info.Resource)
	i := slices.IndexFunc(resources, func(r resource) bool { return r.GroupVersionResource == gvr })
	if i < 0 {
		return req, resource{GroupVersionResource: gvr}, false
	}
	return req, resources[i], true
}

func (s *Server) discovery(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	served := slices.DeleteFunc(slices.Clone(resources), func(r resource) bool { return s.absent[r.Group] })
	s.mu.Unlock()
	version := metav1.TypeMeta{APIVersion: "v1"}
	switch path := r.URL.Path; path {
	case "/version":
		write(w, http.StatusOK, map[string]string{"gitVersion": "v1.34.0"})
	case "/api":
		version.Kind = "APIVersions"
		write(w, http.StatusOK, metav1.APIVersions{TypeMeta: version, Versions: []string{"v1"}})
	case "/apis":
		version.Kind = "APIGroupList"
		l := metav1.APIGroupList{TypeMeta: version}
		for _, r := range served {
			v := metav1.GroupVersionForDiscovery{GroupVersion: r.GroupVersion().String(), Version: r.Version}
			if r.Group != "" && !slices.ContainsFunc(l.Groups, func(g metav1.APIGroup) bool { return g.Name == r.Group }) {
				l.Groups = append(l.Groups, metav1.APIGroup{Name: r.Group, Versions: []metav1.GroupVersionForDiscovery{v}, PreferredVersion: v})
			}
		}
		write(w, http.StatusOK, l)
	default:
		version.Kind = "APIResourceList"
		l := metav1.APIResourceList{TypeMeta: version, GroupVersion: strings.TrimPrefix(strings.TrimPrefix(path, "/apis/"), "/api/")}
		for _, r := range served {
			if r.GroupVersionResource == Pods && l.GroupVersion == "v1" { // kubectl drain looks for it
				l.APIResources = append(l.APIResources, metav1.APIResource{Name: "pods/eviction", Kind: "Eviction", Namespaced: true,
					Group: "policy", Version: "v1", Verbs: metav1.Verbs{"create"}})
			}
			if r.GroupVersion().String() == l.GroupVersion {
				l.APIResources = append(l.APIResources, metav1.APIResource{Name: r.Resource, Kind: r.kind, Namespaced: r.namespaced,
					Verbs: metav1.Verbs{"get", "list", "watch", "create", "update", "patch", "delete"}})
			}
		}
		if len(l.APIResources) == 0 {
			fail(w, apierrors.NewNotFound(schema.GroupResource{}, path))
			return
		}
		write(w, http.StatusOK, l)
	}
}

// answer serves everything but watches.
func (s *Server) answer(r *http.Request, res resource, req Request) (any, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !res.namespaced {
		req.Namespace = "" // the path of a Namespace has its own
	}
	key := req.Namespace + "/" + req.Name
	old := s.objs[res.GroupVersionResource][key]
	if req.Verb != "list" && req.Verb != "create" && old == nil {
		return nil, apierrors.NewNotFound(res.GroupResource(), req.Name)
	}
	switch req.Verb {
	case "get":
		return old, nil
	case "list":
		sel, err := selector(r, req.Namespace)
		if err != nil {
			return nil, err
		}
		items := []any{}
		for _, k := range slices.Sorted(maps.Keys(s.objs[res.GroupVersionResource])) {
			if u := s.objs[res.GroupVersionResource][k]; sel(u) {
				items = append(items, u.Object)
			}
		}
		return map[string]any{"apiVersion": res.GroupVersion().String(), "kind": res.kind + "List",
			"metadata": map[string]any{"resourceVersion": strconv.Itoa(len(s.log))}, "items": items}, nil
	case "delete":
		var o metav1.DeleteOptions
		if len(body) > 0 && json.Unmarshal(body, &o) == nil && o.Preconditions != nil {
			if p := o.Preconditions; p.UID != nil && *p.UID != old.GetUID() || p.ResourceVersion != nil && *p.ResourceVersion != old.GetResourceVersion() {
				return nil, conflict(res, req)
			}
		}
		if err := s.admit(res, req, nil, old); err != nil {
			return nil, err
		}
		s.remove(res.GroupVersionResource, key)
		return old, nil
	case "patch":
		u, err := patched(old, types.PatchType(r.Header.Get("Content-Type")), body)
		if err != nil {
			return nil, err
		}
		return s.replace(res, old, u, req)
	}
	u, err := decode(body, res)
	if err != nil {
		return nil, err
	}
	if req.Verb == "update" {
		return s.replace(res, old, u, req)
	}
	u.SetNamespace(req.Namespace)
	if values, _, _ := unstructured.NestedStringMap(u.Object, "stringData"); res.GroupVersionResource == Secrets && len(values) > 0 {
		for k, v := range values {
			_ = unstructured.SetNestedField(u.Object, base64.StdEncoding.EncodeToString([]byte(v)), "data", k)
		}
		delete(u.Object, "stringData")
	}
	if err := s.admit(res, req, u, nil); err != nil {
		return nil, err
	}
	switch {
	case res.kind == "TokenReview":
		return s.review(u)
	case res.kind == "SelfSubjectAccessReview":
		return s.reviewAccess(u, req)
	case req.Subresource == "eviction":
		if old == nil {
			return nil, apierrors.NewNotFound(res.GroupResource(), req.Name)
		}
		s.remove(res.GroupVersionResource, key)
		return metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: metav1.StatusSuccess}, nil
	}
	if u.GetName() == "" {
		u.SetName(u.GetGenerateName() + string(uuid.NewUUID()))
	}
	if res.GroupVersionResource == CSRs {
		if err := setRequester(u, req); err != nil {
			return nil, err
		}
	}
	if s.objs[res.GroupVersionResource][req.Namespace+"/"+u.GetName()] != nil {
		return nil, apierrors.NewAlreadyExists(res.GroupResource(), u.GetName())
	}
	if r.URL.Query().Has("dryRun") {
		return u, nil
	}
	if res.Group == edgev1.GroupName {
		delete(u.Object, "status")
	}
	u.SetCreationTimestamp(metav1.Time{}) // only Put may choose it
	s.store(res.GroupVersionResource, u)
	return u, nil
}

func (s *Server) remove(res schema.GroupVersionResource, key string) {
	old := s.objs[res][key].DeepCopy()
	delete(s.objs[res], key)
	s.happened(res, watch.Deleted, old)
	if res.Resource != "namespaces" {
		return
	}
	for res, objs := range s.objs {
		for key, o := range objs {
			if o.GetNamespace() == old.GetName() {
				s.remove(res, key)
			}
		}
	}
}

func conflict(res resource, req Request) error {
	return apierrors.NewConflict(res.GroupResource(), req.Name, errors.New("the object has been modified"))
}

// replace saves u over old: the status alone, or all but the status.
func (s *Server) replace(res resource, old, u *unstructured.Unstructured, req Request) (any, error) {
	if rv := u.GetResourceVersion(); rv != "" && rv != old.GetResourceVersion() {
		return nil, conflict(res, req)
	}
	if err := s.checkSigner(old, req); err != nil {
		return nil, err
	}
	next, from := u, old
	if req.Subresource == "status" || req.Subresource == "approval" {
		next, from = old.DeepCopy(), u
	}
	if st, ok := from.Object["status"]; ok {
		next.Object["status"] = st
	} else {
		delete(next.Object, "status")
	}
	if err := s.admit(res, req, next, old); err != nil {
		return nil, err
	}
	s.store(res.GroupVersionResource, next)
	return next, nil
}

func (s *Server) review(u *unstructured.Unstructured) (any, error) {
	token, _, _ := unstructured.NestedString(u.Object, "spec", "token")
	user, ok := s.Users[token]
	return authnv1.TokenReview{TypeMeta: metav1.TypeMeta{APIVersion: "authentication.k8s.io/v1", Kind: "TokenReview"},
		Status: authnv1.TokenReviewStatus{Authenticated: ok, User: user}}, nil
}

func (s *Server) reviewAccess(u *unstructured.Unstructured, req Request) (any, error) {
	var r authzv1.SelfSubjectAccessReview
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &r); err != nil {
		return nil, err
	}
	a := r.Spec.ResourceAttributes
	r.Status.Allowed = s.Authorize == nil || s.Authorize(Request{User: req.User, Groups: req.Groups, Verb: a.Verb, Group: a.Group,
		Resource: a.Resource, Subresource: a.Subresource, Namespace: a.Namespace, Name: a.Name})
	return r, nil
}

func patched(old *unstructured.Unstructured, typ types.PatchType, patch []byte) (*unstructured.Unstructured, error) {
	doc, err := old.MarshalJSON()
	if err != nil {
		return nil, err
	}
	switch typ {
	case types.MergePatchType:
		doc, err = jsonpatch.MergePatch(doc, patch)
	case types.JSONPatchType:
		var p jsonpatch.Patch
		if p, err = jsonpatch.DecodePatch(patch); err == nil {
			doc, err = p.Apply(doc)
		}
	case types.StrategicMergePatchType:
		var typed runtime.Object
		if typed, err = scheme.New(old.GroupVersionKind()); err == nil {
			doc, err = strategicpatch.StrategicMergePatch(doc, patch, typed)
		}
	default:
		err = fmt.Errorf("patch type %q", typ)
	}
	if err != nil {
		return nil, apierrors.NewBadRequest(err.Error())
	}
	u := &unstructured.Unstructured{}
	return u, u.UnmarshalJSON(doc)
}

// decode reads a request body in JSON or protobuf.
func decode(body []byte, res resource) (*unstructured.Unstructured, error) {
	if len(body) > 0 && body[0] == '{' {
		u := &unstructured.Unstructured{}
		return u, u.UnmarshalJSON(body)
	}
	obj, gvk, err := clientgoscheme.Codecs.UniversalDeserializer().Decode(body, nil, nil)
	if err != nil {
		return nil, apierrors.NewBadRequest(err.Error())
	}
	u, err := toUnstructured(obj)
	if err == nil {
		u.SetGroupVersionKind(*gvk)
	}
	return u, err
}

// selector is the request's label and field selectors; a field is its path in the object.
func selector(r *http.Request, namespace string) (func(*unstructured.Unstructured) bool, error) {
	ls, err := labels.Parse(r.URL.Query().Get("labelSelector"))
	if err != nil {
		return nil, apierrors.NewBadRequest(err.Error())
	}
	fs, err := fields.ParseSelector(r.URL.Query().Get("fieldSelector"))
	if err != nil {
		return nil, apierrors.NewBadRequest(err.Error())
	}
	return func(u *unstructured.Unstructured) bool {
		set := fields.Set{}
		for _, q := range fs.Requirements() {
			set[q.Field], _, _ = unstructured.NestedString(u.Object, strings.Split(q.Field, ".")...)
		}
		return (namespace == "" || u.GetNamespace() == namespace) && ls.Matches(labels.Set(u.GetLabels())) && fs.Matches(set)
	}, nil
}

func (s *Server) watch(w http.ResponseWriter, r *http.Request, res resource, req Request) {
	q := r.URL.Query()
	if q.Has("sendInitialEvents") { // client-go then lists
		fail(w, apierrors.NewInvalid(schema.GroupKind{Kind: "ListOptions"}, "", nil))
		return
	}
	sel, err := selector(r, req.Namespace)
	pos, perr := strconv.Atoi(q.Get("resourceVersion"))
	if err = errors.Join(err, perr); err != nil {
		fail(w, apierrors.NewBadRequest(err.Error()))
		return
	}
	w.Header().Set("Content-Type", runtime.ContentTypeJSON)
	w.WriteHeader(http.StatusOK)
	flush := http.NewResponseController(w).Flush
	_ = flush()
	enc := json.NewEncoder(w)
	timeout := time.Hour
	if n, _ := strconv.Atoi(q.Get("timeoutSeconds")); n > 0 {
		timeout = time.Duration(n) * time.Second
	}
	end := time.After(timeout)
	for {
		s.mu.Lock()
		pending, changed := s.log[min(pos, len(s.log)):], s.changed
		s.mu.Unlock()
		for _, e := range pending {
			pos++
			if e.resource == res.GroupVersionResource && sel(e.obj) {
				if enc.Encode(map[string]any{"type": e.typ, "object": e.obj.Object}) != nil {
					return
				}
			}
		}
		_ = flush()
		select {
		case <-r.Context().Done():
			return
		case <-end:
			return
		case <-changed:
		}
	}
}

func write(w http.ResponseWriter, code int, obj any) {
	w.Header().Set("Content-Type", runtime.ContentTypeJSON)
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(obj)
}

func fail(w http.ResponseWriter, err error) {
	st := apierrors.NewInternalError(err).Status()
	if api := apierrors.APIStatus(nil); errors.As(err, &api) {
		st = api.Status()
	}
	st.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}
	write(w, int(st.Code), st)
}
