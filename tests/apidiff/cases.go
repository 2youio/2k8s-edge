package main

import (
	"net/http"
	"net/url"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

const (
	asJSON     = runtime.ContentTypeJSON
	asProtobuf = runtime.ContentTypeProtobuf
	asYAML     = runtime.ContentTypeYAML
	metaV1     = ";g=meta.k8s.io;v=v1"
	table      = asJSON + ";as=Table" + metaV1
	metadata   = asJSON + ";as=PartialObjectMetadata" + metaV1
	metadatas  = asJSON + ";as=PartialObjectMetadataList" + metaV1
	aggregated = asJSON + ";g=apidiscovery.k8s.io;v=v2;as=APIGroupDiscoveryList," + asJSON

	inNamespace    = "/api/v1/namespaces/" + namespace
	configMaps     = inNamespace + "/configmaps"
	pods           = inNamespace + "/pods"
	services       = inNamespace + "/services"
	endpointSlices = "/apis/discovery.k8s.io/v1/namespaces/" + namespace + "/endpointslices"
	secrets        = inNamespace + "/secrets"
	deployments    = "/apis/apps/v1/namespaces/" + namespace + "/deployments"
	sites          = "/apis/edge.2you.io/v1alpha1/sites"
	reviews        = "/apis/authorization.k8s.io/v1/"
)

// request is sent to both servers.
type request struct {
	as          string // whose token, a key of cluster.tokens; the reader's if empty
	method      string // GET if empty
	path        string
	accept      string // JSON if empty
	body        string // JSON, unless contentType says otherwise
	contentType string
}

// expected is how 2k8s-kube-api's answer differs.
type expected struct {
	code int
	why  string
	may  bool // it may also be the same: that depends on the cluster
}

type testCase struct {
	name string
	request
	online, offline expected
}

// same is an answer that does not differ.
var same expected

// What the cache does not answer offline.
var (
	write       = expected{code: 503, why: "writes are refused offline, and never sent later"}
	refusedRead = expected{code: 503, why: "a refusal is not stored: rights may have changed"}
	notCached   = expected{code: 503, why: "the cache does not answer this kind of request"}
	notKnown    = expected{code: 503, why: "the cache has no answer of the apiserver to this"}
)

// Other differences.
var (
	badToken  = expected{code: 401, why: "the node checks the token itself, and says what is wrong with it"}
	anonymous = expected{code: 401, why: "a client without credentials is not let through, also where the cluster has rights for system:anonymous"}
	notServed = expected{code: 404, why: "the cache keeps that the apiserver has no such API, but not the text of its answer"}
	whole     = expected{code: 200, why: "the cache asks for whole sets, and answers them whatever the limit is"}
	oldest    = expected{code: 200, why: "the cache's history begins with its own first list, so the watch ends with 410 sooner", may: true}
)

func query(path string, keysAndValues ...string) string {
	q := url.Values{}
	for i := 0; i < len(keysAndValues); i += 2 {
		q.Set(keysAndValues[i], keysAndValues[i+1])
	}
	return path + "?" + q.Encode()
}

func dryRun(path string) string { return query(path, "dryRun", "All") }

func watchOf(path string, keysAndValues ...string) string {
	return query(path, append(keysAndValues, "watch", "true", "timeoutSeconds", "3")...)
}

func get(name, path string, offline expected) testCase {
	return testCase{name: name, request: request{path: path}, offline: offline}
}

func getAs(name, accept, path string, offline expected) testCase {
	return testCase{name: name, request: request{path: path, accept: accept}, offline: offline}
}

func getBy(name, user, path string, offline expected) testCase {
	return testCase{name: name, request: request{as: user, path: path}, offline: offline}
}

func send(name, method, path, body string) testCase {
	return testCase{name: name, request: request{method: method, path: path, body: body}, offline: write}
}

const newConfigMap = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"new"},"data":{"a":"b"}}`

var cases = []testCase{
	// Reads that are answered from the cache.
	get("a list", configMaps, same),
	get("an object", configMaps+"/a", same),
	getAs("a list in protobuf", asProtobuf+","+asJSON, configMaps, same),
	getAs("an object in protobuf", asProtobuf, configMaps+"/a", same),
	getAs("a list as metadata", metadatas, configMaps, same),
	getAs("an object as metadata", metadata, configMaps+"/a", same),
	getAs("a list as metadata in protobuf", asProtobuf+";as=PartialObjectMetadataList"+metaV1, configMaps, same),
	getAs("any type", "*/*", configMaps, same),
	get("an indented object", query(configMaps+"/a", "pretty", "true"), same),
	get("a custom resource", sites+"/"+siteName, same),
	getAs("a custom resource, protobuf first", asProtobuf+","+asJSON, sites+"/"+siteName, same),
	getAs("a custom resource as metadata", metadata, sites+"/"+siteName, same),
	get("the status of a custom resource", sites+"/"+siteName+"/status", same),
	get("pods", pods, same),
	get("services", services, same),
	get("the status of a pod", pods+"/waiting/status", same),
	get("an object that does not exist, in a listed set", configMaps+"/none", same),
	get("an empty list", inNamespace+"/endpoints", same),
	getBy("one object, as a client that may read no other", "narrow", configMaps+"/a", same),

	// Selectors.
	get("labels: equal", query(configMaps, "labelSelector", "tier=front"), same),
	get("labels: not equal", query(configMaps, "labelSelector", "tier!=front"), same),
	get("labels: in", query(configMaps, "labelSelector", "tier in (front,back)"), same),
	get("labels: not in", query(configMaps, "labelSelector", "tier notin (front)"), same),
	get("labels: exists", query(configMaps, "labelSelector", "tier"), same),
	get("labels: does not exist", query(configMaps, "labelSelector", "!tier"), same),
	get("labels: greater", query(configMaps, "labelSelector", "weight>5"), same),
	get("labels: two terms", query(configMaps, "labelSelector", "tier=front,weight"), same),
	get("labels: invalid", query(configMaps, "labelSelector", "a in"), notKnown),
	get("fields: name", query(configMaps, "fieldSelector", "metadata.name=a"), same),
	get("fields: name of none", query(configMaps, "fieldSelector", "metadata.name=none"), same),
	get("fields: not this name", query(configMaps, "fieldSelector", "metadata.name!=a"), same),
	get("fields: namespace", query(configMaps, "fieldSelector", "metadata.namespace="+namespace), same),
	get("fields: another namespace", query(configMaps, "fieldSelector", "metadata.namespace=other"), same),
	get("fields: name and labels", query(configMaps, "fieldSelector", "metadata.name=a", "labelSelector", "tier=front"), same),
	get("fields: node of a pod", query(pods, "fieldSelector", "spec.nodeName=none"), same),
	get("fields: pods on no node", query(pods, "fieldSelector", "spec.nodeName="), same),
	get("fields: not this node", query(pods, "fieldSelector", "spec.nodeName!=none"), same),
	get("fields: services with an address", query(services, "fieldSelector", "spec.clusterIP!=None"), same),
	get("fields: headless services", query(services, "fieldSelector", "spec.clusterIP=None"), same),
	get("fields: name of a custom resource", query(sites, "fieldSelector", "metadata.name="+siteName), same),
	get("fields: phase of a pod", query(pods, "fieldSelector", "status.phase=Pending"), notCached),
	get("fields: restart policy of a pod", query(pods, "fieldSelector", "spec.restartPolicy=Always"), notCached),
	get("fields: node of a ConfigMap", query(configMaps, "fieldSelector", "spec.nodeName=none"), notCached),
	get("fields: one that nothing has", query(configMaps, "fieldSelector", "spec.none=1"), notCached),
	get("fields: invalid", query(configMaps, "fieldSelector", "metadata.name"), notKnown),

	// EndpointSlices, which a node in a site passes through and filters.
	get("endpoint slices", endpointSlices, same),
	getAs("an endpoint slice in protobuf", asProtobuf, endpointSlices+"/address", same),
	getAs("endpoint slices as metadata", metadatas, endpointSlices, same),
	get("endpoint slices: labels", query(endpointSlices, "labelSelector", "kubernetes.io/service-name=address"), same),
	get("endpoint slices: invalid labels", query(endpointSlices, "labelSelector", "a in"), notKnown),
	get("endpoint slices: a limit that is no number", query(endpointSlices, "limit", "x"), notKnown),
	get("endpoint slices: a match without a version", query(endpointSlices, "resourceVersionMatch", "NotOlderThan"), notKnown),
	get("endpoint slices: an unknown match", query(endpointSlices, "resourceVersion", "1", "resourceVersionMatch", "Some"), notKnown),
	get("watch: endpoint slices", watchOf(endpointSlices), same),
	getAs("watch: endpoint slices, protobuf", asProtobuf, watchOf(endpointSlices), same),
	{name: "watch: endpoint slices, too old a version", request: request{path: watchOf(endpointSlices, "resourceVersion", "1")}, online: oldest, offline: oldest},

	// Versions and pages.
	get("any version", query(configMaps, "resourceVersion", "0"), same),
	get("an object in any version", query(configMaps+"/a", "resourceVersion", "0"), same),
	get("a version or newer", query(configMaps, "resourceVersion", "1", "resourceVersionMatch", "NotOlderThan"), same),
	get("exactly version 1", query(configMaps, "resourceVersion", "1", "resourceVersionMatch", "Exact"), notCached),
	get("a match without a version", query(configMaps, "resourceVersionMatch", "NotOlderThan"), notKnown),
	get("an unknown match", query(configMaps, "resourceVersion", "1", "resourceVersionMatch", "Some"), notKnown),
	get("a version that is no number", query(configMaps, "resourceVersion", "x"), notKnown),
	get("a version of the future", query(configMaps, "resourceVersion", "999999999999"), expected{code: 200, why: "offline the newest that the cache has is the best there is"}),
	{name: "a page", request: request{path: query(configMaps, "limit", "2")}, online: whole, offline: whole},
	get("a page of all", query(configMaps, "limit", "500"), same),
	get("the next page of none", query(configMaps, "limit", "2", "continue", "x"), notCached),
	get("a limit that is no number", query(configMaps, "limit", "x"), notKnown),

	// Reads that are not for the cache.
	getAs("a Table of a list", table+","+asJSON, configMaps, notCached),
	getAs("a Table of an object", table, configMaps+"/a", notCached),
	getAs("a Table of custom resources", table, sites, notCached),
	getAs("YAML", asYAML, configMaps+"/a", notCached),
	getAs("a type that nothing has", "text/csv", configMaps+"/a", notCached),
	getAs("a custom resource in protobuf only", asProtobuf, sites+"/"+siteName, notCached),
	getAs("a kind that is not one of answers", asJSON+";as=Nothing"+metaV1, configMaps, notCached),
	get("the scale of a Deployment", deployments+"/none/scale", notCached),
	get("the log of a pod that waits", pods+"/waiting/log", notCached),
	get("a subresource that does not exist", configMaps+"/a/none", notCached),
	get("the status of what has none", configMaps+"/a/status", notKnown),
	get("a proxy to a pod", pods+"/waiting/proxy/", notCached),
	get("a type that does not exist", inNamespace+"/nones", notServed),
	get("a group that does not exist", "/apis/none.2you.io/v1/nones", notKnown),
	get("a version that does not exist", "/apis/apps/v0/deployments", notKnown),
	{name: "HEAD", request: request{method: http.MethodHead, path: configMaps + "/a"}, offline: notCached},
	{name: "OPTIONS", request: request{method: http.MethodOptions, path: configMaps + "/a"}, offline: notCached},

	// Refusals.
	get("forbidden: list", secrets, refusedRead),
	get("forbidden: get", secrets+"/secret", refusedRead),
	get("forbidden: all namespaces", "/api/v1/configmaps", refusedRead),
	get("forbidden: another namespace", "/api/v1/namespaces/default/configmaps", refusedRead),
	getBy("forbidden: a list, as a client that may read one", "narrow", configMaps, refusedRead),
	getBy("forbidden: another object", "narrow", configMaps+"/b", refusedRead),
	getBy("a token that is none", "garbage", configMaps, notKnown),
	getBy("a token with another signature", "forged", configMaps, badToken),
	getBy("a token for another audience", "audience", configMaps, badToken),
	{name: "no token", request: request{as: "nobody", path: configMaps}, online: anonymous, offline: anonymous},

	// Watches.
	get("watch: from now", watchOf(configMaps), same),
	get("watch: from any version", watchOf(configMaps, "resourceVersion", "0"), same),
	get("watch: labels", watchOf(configMaps, "labelSelector", "tier=front"), same),
	get("watch: one object", watchOf(configMaps, "fieldSelector", "metadata.name=a"), same),
	get("watch: initial events", watchOf(configMaps, "sendInitialEvents", "true", "resourceVersionMatch", "NotOlderThan", "allowWatchBookmarks", "true"), same),
	get("watch: initial events without a match", watchOf(configMaps, "sendInitialEvents", "true", "allowWatchBookmarks", "true"), notKnown),
	get("watch: initial events without bookmarks", watchOf(configMaps, "sendInitialEvents", "true", "resourceVersionMatch", "NotOlderThan"), same),
	getAs("watch: protobuf", asProtobuf, watchOf(configMaps), same),
	getAs("watch: metadata", metadata, watchOf(configMaps), same),
	getAs("watch: custom resources", asProtobuf+","+asJSON, watchOf(sites, "fieldSelector", "metadata.name="+siteName), same),
	getAs("watch: Tables", table, watchOf(configMaps), notCached),
	get("watch: phase of a pod", watchOf(pods, "fieldSelector", "status.phase=Pending"), notCached),
	get("watch: a version that is no number", watchOf(configMaps, "resourceVersion", "x"), notKnown),
	{name: "watch: too old a version", request: request{path: watchOf(configMaps, "resourceVersion", "1")}, online: oldest, offline: oldest},
	get("watch: a match without initial events", watchOf(configMaps, "resourceVersionMatch", "NotOlderThan"), notKnown),
	get("watch: forbidden", watchOf(secrets), refusedRead),
	get("watch: an object by its path", watchOf(configMaps+"/a"), notCached),
	get("watch: the deprecated path", query("/api/v1/watch/namespaces/"+namespace+"/configmaps", "timeoutSeconds", "3"), notCached),

	// Writes, none of which changes anything.
	send("create", http.MethodPost, dryRun(configMaps), newConfigMap),
	{name: "create one that is there", request: request{method: http.MethodPost, path: dryRun(configMaps),
		body: `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"a"}}`}, offline: same},
	send("create an invalid one", http.MethodPost, dryRun(configMaps), `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"A B"}}`),
	send("create from no JSON", http.MethodPost, dryRun(configMaps), `{`),
	send("create, forbidden", http.MethodPost, dryRun(secrets), `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"new"}}`),
	send("update of an old version", http.MethodPut, dryRun(configMaps+"/a"), `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"a","resourceVersion":"1"}}`),
	{name: "patch", request: request{method: http.MethodPatch, path: dryRun(configMaps + "/a"),
		body: `{"data":{"x":"y"}}`, contentType: string(types.MergePatchType)}, offline: write},
	{name: "patch of an unknown type", request: request{method: http.MethodPatch, path: dryRun(configMaps + "/a"),
		body: `{}`, contentType: "application/x-none"}, offline: write},
	send("delete, forbidden", http.MethodDelete, dryRun(configMaps+"/a"), ""),

	// Reviews.
	send("may I list ConfigMaps", http.MethodPost, reviews+"selfsubjectaccessreviews", accessReview("list", "configmaps")),
	send("may I list Secrets", http.MethodPost, reviews+"selfsubjectaccessreviews", accessReview("list", "secrets")),
	send("what may I", http.MethodPost, reviews+"selfsubjectrulesreviews", `{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectRulesReview","spec":{"namespace":"`+namespace+`"}}`),
	send("who am I", http.MethodPost, "/apis/authentication.k8s.io/v1/selfsubjectreviews", `{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview"}`),
	send("may another, forbidden", http.MethodPost, reviews+"subjectaccessreviews", `{"apiVersion":"authorization.k8s.io/v1","kind":"SubjectAccessReview","spec":{"user":"x","nonResourceAttributes":{"path":"/","verb":"get"}}}`),

	// Paths that are of no resource.
	get("the version", "/version", same),
	get("the core group", "/api", same),
	get("the groups", "/apis", same),
	getAs("the groups with their resources", aggregated, "/apis", same),
	get("the resources of a version", "/apis/apps/v1", same),
	get("the resources of the core group", "/api/v1", same),
	get("a group", "/apis/apps", same),
	get("the resources of a group that does not exist", "/apis/none.2you.io/v1", notKnown),
	get("OpenAPI v3", "/openapi/v3", same),
	get("OpenAPI v3 of a group", "/openapi/v3/apis/apps/v1", same),
	get("OpenAPI v2", "/openapi/v2", same),
	get("the issuer", "/.well-known/openid-configuration", notCached),
	get("the root", "/", notCached),
	get("metrics, forbidden", "/metrics", notCached),
	get("a path that does not exist", "/none", notCached),
}

func accessReview(verb, resource string) string {
	return `{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","spec":{"resourceAttributes":{"namespace":"` +
		namespace + `","verb":"` + verb + `","resource":"` + resource + `"}}}`
}
