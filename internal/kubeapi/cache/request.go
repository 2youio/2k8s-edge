package cache

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/munnerz/goautoneg"
	"k8s.io/apimachinery/pkg/api/validate/content"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metainternalversionscheme "k8s.io/apimachinery/pkg/apis/meta/internalversion/scheme"
	"k8s.io/apimachinery/pkg/apis/meta/internalversion/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/httpstream"
)

const (
	verbGet   = "get"
	verbList  = "list"
	verbWatch = "watch"
)

// Resources that the cache treats in a way of their own.
var (
	podsResource     = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	nodesResource    = schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
	servicesResource = schema.GroupVersionResource{Version: "v1", Resource: "services"}
)

// selectable reports whether the cache answers field selectors on field.
func selectable(gvr schema.GroupVersionResource, field string) bool {
	switch field {
	case "metadata.name", "metadata.namespace":
		return true
	case "spec.nodeName":
		return gvr == podsResource
	case "spec.clusterIP": // the kubelet's Services: those that are not headless
		return gvr == servicesResource
	}
	return false
}

// cacheableParams are the query parameters of requests the cache answers.
var cacheableParams = map[string]bool{
	"resourceVersion": true, "resourceVersionMatch": true, "labelSelector": true,
	"fieldSelector": true, "watch": true, "allowWatchBookmarks": true, "timeoutSeconds": true,
	"limit": true, "sendInitialEvents": true, "timeout": true, "pretty": true,
}

// request is a get, list or watch the cache can answer.
type request struct {
	id          Identity // of the client
	verb        string
	gvr         schema.GroupVersionResource
	namespace   string
	name        string
	subresource string
	labels      labels.Selector
	fields      fields.Selector
	from        uint64 // the resourceVersion, if versioned
	versioned   bool
	timeout     time.Duration
	bookmarks   bool
	initial     bool // sendInitialEvents=true
	target      target
	flight      *flight // of an online read of kept objects
}

// selector is the identity-independent part of a selection's key.
type selector struct {
	Get         bool   `json:"get,omitempty"`
	Group       string `json:"group,omitempty"`
	Version     string `json:"version"`
	Resource    string `json:"resource"`
	Namespace   string `json:"namespace,omitempty"`
	Name        string `json:"name,omitempty"`
	Subresource string `json:"subresource,omitempty"`
	Labels      string `json:"labels,omitempty"`
	Fields      string `json:"fields,omitempty"`
}

// keySep separates the parts of a selector's key.
const keySep = "\x1f"

func (s selector) key() string {
	kind := "l"
	if s.Get {
		kind = "g"
	}
	return strings.Join([]string{kind, s.Group, s.Version, s.Resource, s.Namespace, s.Name,
		s.Subresource, s.Labels, s.Fields}, keySep)
}

// getPrefix starts the keys of all gets in s's namespace of its resource.
func (s selector) getPrefix() string {
	return strings.Join([]string{"g", s.Group, s.Version, s.Resource, s.Namespace, ""}, keySep)
}

// listPrefix starts the keys of all lists of s's resource.
func (s selector) listPrefix() string {
	return strings.Join([]string{"l", s.Group, s.Version, s.Resource, ""}, keySep)
}

func (s selector) gvr() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: s.Group, Version: s.Version, Resource: s.Resource}
}

func (r *request) selector() selector {
	s := selector{Group: r.gvr.Group, Version: r.gvr.Version, Resource: r.gvr.Resource, Namespace: r.namespace}
	if r.verb == verbGet {
		s.Get, s.Name, s.Subresource = true, r.name, r.subresource
		return s
	}
	s.Labels, s.Fields = r.labels.String(), r.fields.String()
	return s
}

// splitPath splits a resource path into its group, version and the rest; false
// for discovery, /version and other non-resource paths.
func splitPath(p string) (gv schema.GroupVersion, rest []string, ok bool) {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case len(parts) >= 3 && parts[0] == "api":
		return schema.GroupVersion{Version: parts[1]}, parts[2:], true
	case len(parts) >= 4 && parts[0] == "apis":
		return schema.GroupVersion{Group: parts[1], Version: parts[2]}, parts[3:], true
	}
	return gv, nil, false
}

// splitNamespace splits the namespace, if there is one, off the rest that splitPath returns.
func splitNamespace(parts []string) (namespace string, rest []string) {
	// As the apiserver: namespaces/<ns>/status and /finalize are of the Namespace.
	if parts[0] == "namespaces" && len(parts) > 2 && parts[2] != "status" && parts[2] != "finalize" {
		return parts[1], parts[2:]
	}
	return "", parts
}

// objectPath is the selector of the object that a path is of, without a name if it is of a list, and what follows the name.
func objectPath(p string) (sel selector, sub string, ok bool) {
	gv, parts, ok := splitPath(p)
	if !ok {
		return sel, "", false
	}
	sel = selector{Get: true, Group: gv.Group, Version: gv.Version}
	sel.Namespace, parts = splitNamespace(parts)
	if sel.Resource = parts[0]; len(parts) > 1 {
		sel.Name = parts[1]
	}
	return sel, strings.Join(parts[min(2, len(parts)):], "/"), true
}

// plainPath reports whether p has only segments that can be names: the cache asks upstream by
// a path of its own, which would be another one with "..", "%2F" or nothing in it.
func plainPath(p string) bool {
	return !slices.ContainsFunc(strings.Split(strings.Trim(p, "/"), "/"), func(s string) bool {
		return s == "" || len(content.IsPathSegmentName(s)) > 0
	})
}

// parseRequest returns client id's request if the cache can answer it, else false.
func parseRequest(r *http.Request, id Identity) (*request, bool) {
	gv, parts, ok := splitPath(r.URL.Path)
	if r.Method != http.MethodGet || httpstream.IsUpgradeRequest(r) || !ok || !plainPath(r.URL.Path) ||
		parts[0] == "watch" || parts[0] == "proxy" {
		return nil, false
	}
	req := &request{id: id}
	req.namespace, parts = splitNamespace(parts)
	req.gvr = gv.WithResource(parts[0])
	if len(parts) > 1 {
		req.name = parts[1]
	}
	if len(parts) > 2 {
		req.subresource = parts[2]
	}
	if len(parts) > 3 || (req.subresource != "" && req.subresource != "status") {
		return nil, false
	}
	if !parseQuery(req, r.URL.Query()) {
		return nil, false
	}
	req.target, ok = negotiate(r.Header.Get("Accept"), req.verb, builtinResources[req.gvr])
	return req, ok
}

// listOptions reads q as the apiserver does, which tells the client what is wrong with it: the
// error only says that something is.
func listOptions(q url.Values) (*metainternalversion.ListOptions, error) {
	opts := &metainternalversion.ListOptions{}
	if err := metainternalversionscheme.ParameterCodec.DecodeParameters(q, metav1.SchemeGroupVersion, opts); err != nil {
		return opts, err
	}
	return opts, validation.ValidateListOptions(opts, true).ToAggregate()
}

func parseQuery(req *request, q url.Values) bool {
	for k := range q {
		if !cacheableParams[k] {
			return false
		}
	}
	opts, err := listOptions(q)
	if err != nil || opts.ResourceVersionMatch == metav1.ResourceVersionMatchExact {
		return false
	}
	if opts.ResourceVersion != "" {
		if req.from, err = parseRV(opts.ResourceVersion); err != nil {
			return false
		}
		req.versioned = true
	}
	req.labels, req.fields = labels.Everything(), fields.Everything()
	if opts.LabelSelector != nil {
		req.labels = opts.LabelSelector
	}
	if opts.FieldSelector != nil {
		req.fields = opts.FieldSelector
	}
	for _, f := range req.fields.Requirements() {
		if !selectable(req.gvr, f.Field) {
			return false
		}
	}
	switch {
	case req.name != "":
		if opts.Watch || !req.labels.Empty() || !req.fields.Empty() {
			return false
		}
		req.verb = verbGet
	case opts.Watch:
		req.verb = verbWatch
	default:
		req.verb = verbList
	}
	req.bookmarks = opts.AllowWatchBookmarks
	req.initial = opts.SendInitialEvents != nil
	if req.initial && !*opts.SendInitialEvents {
		return false
	}
	if opts.TimeoutSeconds != nil {
		req.timeout = time.Duration(*opts.TimeoutSeconds) * time.Second
	}
	return req.timeout >= 0
}

// target is the encoding of an answer.
type target struct {
	mediaType string // mediaJSON or mediaProto
	// metaGV is set for as=PartialObjectMetadata(List) answers.
	metaGV *schema.GroupVersion
}

// metaKind is the as= form of a metadata-only answer to verb.
func metaKind(verb string) string {
	if verb == verbList {
		return "PartialObjectMetadataList"
	}
	return "PartialObjectMetadata"
}

// negotiate picks the client's preferred range of accept the cache can answer
// for a resource that is built in or not; false leaves it to the apiserver.
func negotiate(accept, verb string, isBuiltin bool) (target, bool) {
	if strings.TrimSpace(accept) == "" {
		return target{mediaType: mediaJSON}, true
	}
	for _, rng := range goautoneg.ParseAccept(accept) {
		var t target
		switch mt := rng.Type + "/" + rng.SubType; {
		case rng.Q == 0:
			continue
		case mt == mediaJSON, mt == "application/*", mt == "*/*":
			t.mediaType = mediaJSON
		case mt == mediaProto:
			t.mediaType = mediaProto
		default:
			continue
		}
		switch rng.Params["as"] {
		case "":
			if t.mediaType == mediaProto && !isBuiltin {
				continue
			}
		case "Table":
			return target{}, false // kubectl's columns, with plain JSON as a fallback
		case metaKind(verb):
			gv := schema.GroupVersion{Group: rng.Params["g"], Version: rng.Params["v"]}
			if gv.Group != metav1.GroupName || (gv.Version != "v1" && gv.Version != "v1beta1") {
				continue
			}
			t.metaGV = &gv
		default:
			continue
		}
		return t, true
	}
	return target{}, false
}

// watchContentType is the Content-Type of a watch's answer.
func (t target) watchContentType() string {
	if t.mediaType == mediaProto {
		return t.mediaType + ";stream=watch"
	}
	return t.mediaType
}
