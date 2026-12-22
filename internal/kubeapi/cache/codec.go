package cache

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	metav1beta1 "k8s.io/apimachinery/pkg/apis/meta/v1beta1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
)

const (
	mediaJSON  = "application/json"
	mediaProto = "application/vnd.kubernetes.protobuf"
	// storageAccept is what the cache asks upstream: protobuf where the type has it.
	storageAccept = mediaProto + ", " + mediaJSON
)

var (
	scheme = runtime.NewScheme()
	codecs serializer.CodecFactory
	// protoMagic prefixes every enveloped protobuf object.
	protoMagic = []byte{0x6b, 0x38, 0x73, 0x00}
)

func init() {
	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme, metav1.AddMetaToScheme, metav1beta1.AddMetaToScheme,
	} {
		if err := add(scheme); err != nil {
			panic(err)
		}
	}
	codecs = serializer.NewCodecFactory(scheme)
}

// builtin reports whether gvk is a type of client-go's scheme, stored in protobuf.
func builtin(gvk schema.GroupVersionKind) bool {
	return scheme.Recognizes(gvk)
}

func serializerFor(mediaType string) (runtime.SerializerInfo, bool) {
	return runtime.SerializerInfoForMediaType(codecs.SupportedMediaTypes(), mediaType)
}

// decode turns an upstream body of the given media type into a typed object
// for built-in types and an unstructured one for custom resources.
func decode(data []byte, mediaType string) (runtime.Object, error) {
	if mediaType == mediaProto || bytes.HasPrefix(data, protoMagic) {
		obj, gvk, err := codecs.UniversalDeserializer().Decode(data, nil, nil)
		if err != nil {
			return nil, err
		}
		obj.GetObjectKind().SetGroupVersionKind(*gvk)
		return obj, nil
	}
	var tm metav1.TypeMeta
	if err := json.Unmarshal(data, &tm); err != nil {
		return nil, err
	}
	gvk := tm.GroupVersionKind()
	if gvk.Kind == "" {
		return nil, fmt.Errorf("object has no kind")
	}
	if builtin(gvk) {
		obj, _, err := codecs.UniversalDeserializer().Decode(data, nil, nil)
		if err != nil {
			return nil, err
		}
		obj.GetObjectKind().SetGroupVersionKind(gvk)
		return obj, nil
	}
	obj, _, err := unstructured.UnstructuredJSONScheme.Decode(data, nil, nil)
	return obj, err
}

// encodeStored encodes obj as the cache stores it: protobuf when built in, else JSON.
func encodeStored(obj runtime.Object) ([]byte, error) {
	if builtin(obj.GetObjectKind().GroupVersionKind()) {
		info, _ := serializerFor(mediaProto)
		return runtime.Encode(info.Serializer, obj)
	}
	return runtime.Encode(unstructured.UnstructuredJSONScheme, obj)
}

// encode writes obj in mediaType, which must be JSON or protobuf.
func encode(obj runtime.Object, mediaType string) ([]byte, error) {
	if u, ok := obj.(runtime.Unstructured); ok {
		if mediaType != mediaJSON {
			return nil, fmt.Errorf("custom resources have no %s encoding", mediaType)
		}
		return runtime.Encode(unstructured.UnstructuredJSONScheme, u.(runtime.Object))
	}
	info, ok := serializerFor(mediaType)
	if !ok {
		return nil, fmt.Errorf("unsupported media type %q", mediaType)
	}
	return runtime.Encode(info.Serializer, obj)
}

// itemGVK is the kind of the items of a list kind.
func itemGVK(list schema.GroupVersionKind) schema.GroupVersionKind {
	list.Kind = strings.TrimSuffix(list.Kind, "List")
	return list
}

// listItems returns a list's items with their kind set, and its resourceVersion.
func listItems(list runtime.Object) ([]runtime.Object, string, error) {
	items, err := meta.ExtractList(list)
	if err != nil {
		return nil, "", err
	}
	lm, err := meta.ListAccessor(list)
	if err != nil {
		return nil, "", err
	}
	gvk := itemGVK(list.GetObjectKind().GroupVersionKind())
	for _, it := range items {
		if it.GetObjectKind().GroupVersionKind().Kind == "" {
			it.GetObjectKind().SetGroupVersionKind(gvk)
		}
	}
	return items, lm.GetResourceVersion(), nil
}

// newObject returns an empty object of gvk: typed when built in.
func newObject(gvk schema.GroupVersionKind) runtime.Object {
	if builtin(gvk) {
		obj, err := scheme.New(gvk)
		if err == nil {
			obj.GetObjectKind().SetGroupVersionKind(gvk)
			return obj
		}
	}
	if strings.HasSuffix(gvk.Kind, "List") {
		l := &unstructured.UnstructuredList{}
		l.SetGroupVersionKind(gvk)
		return l
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	return u
}

// newList builds a list of kind gvk holding items at resourceVersion rv.
func newList(gvk schema.GroupVersionKind, items []runtime.Object, rv string) (runtime.Object, error) {
	list := newObject(gvk)
	if err := meta.SetList(list, items); err != nil {
		return nil, err
	}
	lm, err := meta.ListAccessor(list)
	if err != nil {
		return nil, err
	}
	lm.SetResourceVersion(rv)
	return list, nil
}

// partial converts obj to a PartialObjectMetadata of meta.k8s.io version gv.
func partial(obj runtime.Object, gv schema.GroupVersion) (*metav1.PartialObjectMetadata, error) {
	p := &metav1.PartialObjectMetadata{}
	switch o := obj.(type) {
	case *unstructured.Unstructured:
		md, _ := o.Object["metadata"].(map[string]any)
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(md, &p.ObjectMeta); err != nil {
			return nil, err
		}
	case metav1.ObjectMetaAccessor:
		om, ok := o.GetObjectMeta().(*metav1.ObjectMeta)
		if !ok {
			return nil, fmt.Errorf("no metadata in %T", obj)
		}
		om.DeepCopyInto(&p.ObjectMeta)
	default:
		return nil, fmt.Errorf("no metadata in %T", obj)
	}
	p.SetGroupVersionKind(gv.WithKind("PartialObjectMetadata"))
	return p, nil
}

// partialList converts items to a PartialObjectMetadataList at rv.
func partialList(items []runtime.Object, rv string, gv schema.GroupVersion) (*metav1.PartialObjectMetadataList, error) {
	l := &metav1.PartialObjectMetadataList{Items: make([]metav1.PartialObjectMetadata, 0, len(items))}
	for _, it := range items {
		p, err := partial(it, gv)
		if err != nil {
			return nil, err
		}
		p.TypeMeta = metav1.TypeMeta{}
		l.Items = append(l.Items, *p)
	}
	l.ResourceVersion = rv
	l.SetGroupVersionKind(gv.WithKind("PartialObjectMetadataList"))
	return l, nil
}

// fieldSet returns the fields the cache can select on locally.
func fieldSet(obj runtime.Object) map[string]string {
	acc, err := meta.Accessor(obj)
	if err != nil {
		return nil
	}
	set := map[string]string{"metadata.name": acc.GetName(), "metadata.namespace": acc.GetNamespace()}
	var m map[string]any
	if u, ok := obj.(runtime.Unstructured); ok {
		m = u.UnstructuredContent()
	} else if m, err = runtime.DefaultUnstructuredConverter.ToUnstructured(obj); err != nil {
		return set
	}
	set["spec.nodeName"], _, _ = unstructured.NestedString(m, "spec", "nodeName")
	return set
}
