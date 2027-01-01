package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/runtime/serializer/streaming"
	"k8s.io/apimachinery/pkg/watch"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
)

// codecs know the built-in types, and what any object can be asked for as.
var codecs = func() serializer.CodecFactory {
	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), metav1.AddMetaToScheme(scheme)); err != nil {
		panic(err)
	}
	return serializer.NewCodecFactory(scheme)
}()

// answer is what is compared of a server's answer.
type answer struct {
	Code        int
	ContentType string
	Body        any // JSON, whatever the encoding was; a watch's events by type and name
	retryAfter  string
}

// requestTimeout is longer than a request takes that comes just after the link broke: the tunnel's keepalive
// finds that out in up to 90 s, and then the request waits 30 s for another tunnel.
const requestTimeout = 150 * time.Second

func (s *server) ask(ctx context.Context, r request, authorization string) (*answer, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var body io.Reader
	if r.body != "" {
		body = strings.NewReader(r.body)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, s.url+r.path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", cmp.Or(r.accept, asJSON))
	if r.body != "" {
		req.Header.Set("Content-Type", cmp.Or(r.contentType, asJSON))
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	a := &answer{Code: resp.StatusCode, ContentType: resp.Header.Get("Content-Type"), retryAfter: resp.Header.Get("Retry-After")}
	if a.Code == http.StatusOK && isWatch(req) {
		a.Body, err = events(resp)
		return a, err
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	a.Body = normalized(data, a.ContentType)
	return a, nil
}

func isWatch(r *http.Request) bool {
	return r.URL.Query().Get("watch") == "true" || strings.HasPrefix(r.URL.Path, "/api/v1/watch/")
}

// normalized is a body as JSON without what may differ between two answers, or as text.
func normalized(data []byte, contentType string) any {
	mt, _, _ := mime.ParseMediaType(contentType)
	var v any
	switch mt {
	case asProtobuf:
		obj, err := decodeProtobuf(data)
		if err != nil {
			return "protobuf that cannot be read: " + err.Error()
		}
		v = obj
	case asJSON:
		if err := json.Unmarshal(data, &v); err != nil {
			return "JSON that cannot be read: " + err.Error()
		}
	default:
		return string(data)
	}
	normalize(v)
	return v
}

func decodeProtobuf(data []byte) (any, error) {
	obj, gvk, err := codecs.UniversalDeserializer().Decode(data, nil, nil)
	if err != nil {
		return nil, err
	}
	obj.GetObjectKind().SetGroupVersionKind(*gvk)
	return runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
}

var (
	// currentVersion is how messages name the version of the moment.
	currentVersion = regexp.MustCompile(`(current: |too old resource version: \d+ \()\d+`)
	age            = regexp.MustCompile(`^(\d+[smhdy])+$`)
)

// normalize takes off v what two answers of one apiserver may differ in: the version and the
// place in a list, the order of a user's rules, ages, and what a dry run makes up.
func normalize(v any) {
	obj, ok := v.(map[string]any)
	if !ok {
		return
	}
	meta, _ := obj["metadata"].(map[string]any)
	if m, ok := obj["message"].(string); ok {
		obj["message"] = currentVersion.ReplaceAllString(m, "${1}N")
	}
	status, _ := obj["status"].(map[string]any)
	for _, k := range []string{"nonResourceRules", "resourceRules"} { // in the order of a Go map
		if rules, ok := status[k].([]any); ok {
			slices.SortFunc(rules, byJSON)
		}
	}
	if rows, isTable := obj["rows"].([]any); isTable {
		delete(meta, "resourceVersion")
		for _, r := range rows {
			r, _ := r.(map[string]any)
			cells, _ := r["cells"].([]any)
			for i, c := range cells {
				if s, _ := c.(string); age.MatchString(s) {
					cells[i] = "an age"
				}
			}
		}
		return
	}
	if _, isList := obj["items"].([]any); isList {
		delete(meta, "resourceVersion")
		if c, _ := meta["continue"].(string); c != "" {
			meta["continue"] = "a token"
		}
		return
	}
	if meta["name"] == "new" {
		for _, k := range []string{"uid", "creationTimestamp", "managedFields"} {
			delete(meta, k)
		}
	}
	fields, _ := meta["managedFields"].([]any)
	for _, f := range fields {
		if f, _ := f.(map[string]any); f["manager"] != fieldOwner {
			delete(f, "time") // of a dry run's patch
		}
	}
}

// byJSON orders values by their JSON.
func byJSON[T any](a, b T) int {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Compare(x, y)
}

// events reads a watch until the server ends it.
func events(resp *http.Response) (any, error) {
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	info, ok := runtime.SerializerInfoForMediaType(codecs.SupportedMediaTypes(), mt)
	if !ok || info.StreamSerializer == nil {
		return nil, fmt.Errorf("a watch in %q", mt)
	}
	dec := streaming.NewDecoder(info.StreamSerializer.Framer.NewFrameReader(resp.Body),
		serializer.WithoutConversionCodecFactory{CodecFactory: codecs}.DecoderToVersion(info.StreamSerializer.Serializer, metav1.SchemeGroupVersion))
	var all []map[string]any
	for {
		var ev metav1.WatchEvent
		if _, _, err := dec.Decode(nil, &ev); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, err
		}
		if e := event(ev, mt); e != nil {
			all = append(all, e)
		}
	}
	// The initial events come in no order that is promised.
	slices.SortFunc(all, byJSON)
	return all, nil
}

// event is one that is compared, or nil: when bookmarks come is up to the server, but for the one
// that ends the initial events.
func event(ev metav1.WatchEvent, contentType string) map[string]any {
	obj := normalized(ev.Object.Raw, contentType)
	if ev.Type == string(watch.Bookmark) {
		o, _ := obj.(map[string]any)
		meta, _ := o["metadata"].(map[string]any)
		if meta["annotations"] == nil {
			return nil
		}
		delete(meta, "resourceVersion")
	}
	return map[string]any{"type": ev.Type, "object": obj}
}
