package cache

import (
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	verbGet   = "get"
	verbList  = "list"
	verbWatch = "watch"
)

// selectableFields are the field selectors the cache answers; others pass through.
var selectableFields = map[string]bool{
	"metadata.name": true, "metadata.namespace": true, "spec.nodeName": true,
}

// cacheableParams are the query parameters of requests the cache answers.
var cacheableParams = map[string]bool{
	"resourceVersion": true, "resourceVersionMatch": true, "labelSelector": true,
	"fieldSelector": true, "watch": true, "allowWatchBookmarks": true, "timeoutSeconds": true,
	"limit": true, "sendInitialEvents": true, "timeout": true, "pretty": true,
}

// request is a get, list or watch the cache can answer.
type request struct {
	verb        string
	gvr         schema.GroupVersionResource
	namespace   string
	name        string
	subresource string
	labels      labels.Selector
	fields      fields.Selector
	rv          string
	timeout     time.Duration
	bookmarks   bool
	initial     bool // sendInitialEvents=true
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

func (s selector) key() string {
	kind := "l"
	if s.Get {
		kind = "g"
	}
	return strings.Join([]string{kind, s.Group, s.Version, s.Resource, s.Namespace, s.Name,
		s.Subresource, s.Labels, s.Fields}, "\x1f")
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

// parseRequest returns the request if the cache can answer it, else false.
func parseRequest(r *http.Request) (*request, bool) {
	if r.Method != http.MethodGet {
		return nil, false
	}
	req := &request{}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case len(parts) >= 3 && parts[0] == "api":
		req.gvr.Version, parts = parts[1], parts[2:]
	case len(parts) >= 4 && parts[0] == "apis":
		req.gvr.Group, req.gvr.Version, parts = parts[1], parts[2], parts[3:]
	default:
		return nil, false
	}
	if parts[0] == "watch" || parts[0] == "proxy" {
		return nil, false
	}
	// As the apiserver: namespaces/<ns>/status and /finalize are of the Namespace.
	if parts[0] == "namespaces" && len(parts) > 1 {
		req.namespace = parts[1]
		if len(parts) > 2 && parts[2] != "status" && parts[2] != "finalize" {
			parts = parts[2:]
		}
	}
	req.gvr.Resource = parts[0]
	if len(parts) > 1 {
		req.name = parts[1]
	}
	if len(parts) > 2 {
		req.subresource = parts[2]
	}
	if len(parts) > 3 || (req.subresource != "" && req.subresource != "status") {
		return nil, false
	}
	if req.gvr.Resource == "namespaces" && req.name != "" {
		req.namespace = ""
	}
	q := r.URL.Query()
	if !parseQuery(req, q) {
		return nil, false
	}
	return req, true
}

func parseQuery(req *request, q url.Values) bool {
	for k := range q {
		if !cacheableParams[k] {
			return false
		}
	}
	if q.Get("resourceVersionMatch") == string(metav1.ResourceVersionMatchExact) {
		return false
	}
	watch := boolParam(q.Get("watch"))
	switch {
	case req.name != "" && watch:
		return false
	case req.name != "":
		req.verb = verbGet
	case watch:
		req.verb = verbWatch
	default:
		req.verb = verbList
	}
	var err error
	if req.labels, err = labels.Parse(q.Get("labelSelector")); err != nil {
		return false
	}
	if req.fields, err = fields.ParseSelector(q.Get("fieldSelector")); err != nil {
		return false
	}
	for _, f := range req.fields.Requirements() {
		if !selectableFields[f.Field] {
			return false
		}
	}
	if req.verb == verbGet && (!req.labels.Empty() || !req.fields.Empty()) {
		return false
	}
	req.rv = q.Get("resourceVersion")
	req.bookmarks = boolParam(q.Get("allowWatchBookmarks"))
	req.initial = boolParam(q.Get("sendInitialEvents"))
	if req.initial && req.verb != verbWatch {
		return false
	}
	if s := q.Get("timeoutSeconds"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return false
		}
		req.timeout = time.Duration(n) * time.Second
	}
	return true
}

func boolParam(s string) bool {
	return s == "1" || s == "true"
}

// target is the encoding of an answer.
type target struct {
	mediaType string // mediaJSON or mediaProto
	// metaGV is set for as=PartialObjectMetadata(List) answers.
	metaGV *schema.GroupVersion
}

// negotiate picks the first media range of accept the cache can answer for a
// resource that is built in or not; false means the apiserver must answer.
func negotiate(accept, verb string, isBuiltin bool) (target, bool) {
	if strings.TrimSpace(accept) == "" {
		return target{mediaType: mediaJSON}, true
	}
	wantAs := "PartialObjectMetadata"
	if verb == verbList {
		wantAs = "PartialObjectMetadataList"
	}
	for _, rng := range strings.Split(accept, ",") {
		mt, params, err := mime.ParseMediaType(strings.TrimSpace(rng))
		if err != nil || params["q"] == "0" {
			continue
		}
		var t target
		switch mt {
		case mediaJSON, "application/*", "*/*":
			t.mediaType = mediaJSON
		case mediaProto:
			t.mediaType = mediaProto
		default:
			continue
		}
		if as := params["as"]; as != "" {
			gv := schema.GroupVersion{Group: params["g"], Version: params["v"]}
			if as != wantAs || gv.Group != metav1.GroupName || (gv.Version != "v1" && gv.Version != "v1beta1") {
				continue
			}
			t.metaGV = &gv
		} else if t.mediaType == mediaProto && !isBuiltin {
			continue
		}
		return t, true
	}
	return target{}, false
}

// contentType is the Content-Type of an answer to verb.
func (t target) contentType(verb string) string {
	ct := t.mediaType
	if t.metaGV != nil {
		as := "PartialObjectMetadata"
		if verb == verbList {
			as = "PartialObjectMetadataList"
		}
		ct += ";as=" + as + ";g=" + t.metaGV.Group + ";v=" + t.metaGV.Version
	}
	if verb == verbWatch && t.mediaType == mediaProto {
		ct += ";stream=watch"
	}
	return ct
}
