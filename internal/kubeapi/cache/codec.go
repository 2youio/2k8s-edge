package cache

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	metav1beta1 "k8s.io/apimachinery/pkg/apis/meta/v1beta1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	kjson "k8s.io/apimachinery/pkg/runtime/serializer/json"
	"k8s.io/apimachinery/pkg/util/json"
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
	for gvk := range clientgoscheme.Scheme.AllKnownTypes() {
		plural, _ := meta.UnsafeGuessKindToResource(gvk)
		builtinResources[plural] = true
	}
}

// builtinResources are the resources whose kind is in client-go's scheme. For
// any other the cache asks JSON: it could not decode their protobuf.
var builtinResources = map[schema.GroupVersionResource]bool{}

// builtin reports whether gvk is a type of client-go's scheme, stored in protobuf.
func builtin(gvk schema.GroupVersionKind) bool {
	return scheme.Recognizes(gvk)
}

func serializerFor(mediaType string) (runtime.SerializerInfo, bool) {
	return runtime.SerializerInfoForMediaType(codecs.SupportedMediaTypes(), mediaType)
}

// decode turns a protobuf or JSON object into a typed object for built-in
// types and an unstructured one for custom resources.
func decode(data []byte) (runtime.Object, error) {
	if !bytes.HasPrefix(data, protoMagic) {
		gvk, err := kjson.DefaultMetaFactory.Interpret(data)
		if err != nil {
			return nil, err
		}
		if gvk.Kind == "" {
			return nil, errors.New("object has no kind")
		}
		if !builtin(*gvk) {
			return decodeCustom(data)
		}
	}
	obj, gvk, err := codecs.UniversalDeserializer().Decode(data, nil, nil)
	if err != nil {
		return nil, err
	}
	obj.GetObjectKind().SetGroupVersionKind(*gvk)
	return obj, nil
}

// decodeCustom tells an object with items of its own from a list by its name.
func decodeCustom(data []byte) (runtime.Object, error) {
	obj, _, err := unstructured.UnstructuredJSONScheme.Decode(data, nil, nil)
	if err == nil {
		l, ok := obj.(*unstructured.UnstructuredList)
		if !ok {
			return obj, nil
		}
		if name, _, _ := unstructured.NestedString(l.Object, "metadata", "name"); name == "" {
			return obj, nil
		}
	}
	var u unstructured.Unstructured
	if json.Unmarshal(data, &u.Object) == nil && u.GetName() != "" {
		return &u, nil
	}
	return obj, err
}

// encodeStored encodes obj as the cache stores it: protobuf when built in, else JSON.
func encodeStored(obj runtime.Object) ([]byte, error) {
	if builtin(obj.GetObjectKind().GroupVersionKind()) {
		return encode(obj, mediaProto)
	}
	return encode(obj, mediaJSON)
}

// encode writes obj in mediaType, which must be JSON or protobuf.
func encode(obj runtime.Object, mediaType string) ([]byte, error) {
	if _, ok := obj.(runtime.Unstructured); ok {
		if mediaType != mediaJSON {
			return nil, fmt.Errorf("custom resources have no %s encoding", mediaType)
		}
		return runtime.Encode(unstructured.UnstructuredJSONScheme, obj)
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
	lm.SetContinue("") // a custom resource's list has the field
	if builtin(gvk) {  // as from the apiserver, the items do not repeat their kind
		err = meta.EachListItem(list, func(it runtime.Object) error {
			it.GetObjectKind().SetGroupVersionKind(schema.GroupVersionKind{})
			return nil
		})
	}
	return list, err
}

// partial converts obj to a PartialObjectMetadata of meta.k8s.io version gv.
func partial(obj runtime.Object, gv schema.GroupVersion) (*metav1.PartialObjectMetadata, error) {
	acc, err := meta.Accessor(obj)
	if err != nil {
		return nil, err
	}
	p := meta.AsPartialObjectMetadata(acc).DeepCopy()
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
		l.Items = append(l.Items, *p)
	}
	l.ResourceVersion = rv
	l.SetGroupVersionKind(gv.WithKind("PartialObjectMetadataList"))
	return l, nil
}

// hasStatus reports whether obj's kind has a status, and so a path of its own for it. Whether that of
// a custom resource has one, the object does not say.
func hasStatus(obj runtime.Object) bool {
	if _, ok := obj.(*unstructured.Unstructured); ok {
		return false
	}
	return reflect.ValueOf(obj).Elem().FieldByName("Status").IsValid()
}

// fieldSet returns obj's selectable fields (see selectable).
func fieldSet(obj metav1.Object) fields.Set {
	set := fields.Set{"metadata.name": obj.GetName(), "metadata.namespace": obj.GetNamespace()}
	switch o := obj.(type) {
	case *corev1.Pod:
		set["spec.nodeName"] = o.Spec.NodeName
	case *corev1.Service:
		set["spec.clusterIP"] = o.Spec.ClusterIP
	}
	return set
}

// statusObject is err as an encodable Status.
func statusObject(err error) *metav1.Status {
	var st apierrors.APIStatus
	if !errors.As(err, &st) {
		st = apierrors.NewInternalError(err)
	}
	status := st.Status()
	status.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}
	return &status
}
