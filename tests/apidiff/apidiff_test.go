package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	certutil "k8s.io/client-go/util/cert"

	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

// TestMain is also the command that TestThroughCommand connects by.
func TestMain(m *testing.M) {
	if address := os.Getenv("APIDIFF_TEST_PIPE"); address != "" {
		if err := run(context.Background(), []string{"pipe", address}, os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func TestJudge(t *testing.T) {
	ok := &answer{Code: 200, ContentType: asJSON, Body: "a"}
	other := &answer{Code: 200, ContentType: asJSON, Body: "b"}
	refused := &answer{Code: 503, ContentType: asJSON, retryAfter: "5"}
	for name, c := range map[string]struct {
		theirs, ours *answer
		want         expected
		err          string // part of it, "" for none
	}{
		"the same":                     {ok, ok, expected{}, ""},
		"another body":                 {ok, other, expected{}, "differ"},
		"another type":                 {ok, &answer{Code: 200, ContentType: asYAML, Body: "a"}, expected{}, "differ"},
		"refused as it should":         {ok, refused, notCached, ""},
		"refused without a delay":      {ok, &answer{Code: 503}, notCached, "Retry-After"},
		"the apiserver's own 503":      {&answer{Code: 503}, &answer{Code: 503}, expected{}, ""},
		"answered, not refused":        {ok, other, notCached, "answers 200, not 503"},
		"no difference left":           {ok, ok, notCached, "should differ"},
		"a difference that may be":     {ok, other, expected{code: 200, may: true}, ""},
		"a difference that may be not": {ok, ok, expected{code: 200, may: true}, ""},
	} {
		err := judge(c.theirs, c.ours, c.want)
		if (err == nil) != (c.err == "") || (err != nil && !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestNormalized(t *testing.T) {
	for name, c := range map[string]struct {
		a, b string
		same bool
	}{
		"a list's version":      {`{"items":[],"metadata":{"resourceVersion":"1"}}`, `{"items":[],"metadata":{"resourceVersion":"2"}}`, true},
		"the place in it":       {`{"items":[],"metadata":{"continue":"x"}}`, `{"items":[],"metadata":{"continue":"y"}}`, true},
		"what is made up":       {`{"metadata":{"name":"new","uid":"1"}}`, `{"metadata":{"name":"new","uid":"2"}}`, true},
		"the time of a dry run": {`{"metadata":{"managedFields":[{"manager":"x","time":"1"}]}}`, `{"metadata":{"managedFields":[{"manager":"x","time":"2"}]}}`, true},
		"an age":                {`{"rows":[{"cells":["a","3s"]}]}`, `{"rows":[{"cells":["a","2m5s"]}]}`, true},
		"the version of now":    {`{"message":"Too large resource version: 9, current: 1"}`, `{"message":"Too large resource version: 9, current: 2"}`, true},
		"the order of rules":    {`{"status":{"resourceRules":[{"verbs":["get"]},{"verbs":["list"]}]}}`, `{"status":{"resourceRules":[{"verbs":["list"]},{"verbs":["get"]}]}}`, true},
		"an object's version":   {`{"metadata":{"name":"a","resourceVersion":"1"}}`, `{"metadata":{"name":"a","resourceVersion":"2"}}`, false},
		"more pages":            {`{"items":[],"metadata":{"continue":"x"}}`, `{"items":[],"metadata":{"continue":""}}`, false},
		"a cell":                {`{"rows":[{"cells":["a"]}]}`, `{"rows":[{"cells":["b"]}]}`, false},
		"an item's kind":        {`{"items":[{"kind":"Pod"}]}`, `{"items":[{}]}`, false},
	} {
		if a, b := normalized([]byte(c.a), asJSON), normalized([]byte(c.b), asJSON); reflect.DeepEqual(a, b) != c.same {
			t.Errorf("%s: %v and %v", name, a, b)
		}
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "a"}}
	info, _ := runtime.SerializerInfoForMediaType(codecs.SupportedMediaTypes(), asProtobuf)
	data, err := runtime.Encode(codecs.EncoderForVersion(info.Serializer, corev1.SchemeGroupVersion), cm)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := normalized(data, asProtobuf).(map[string]any); got["kind"] != "ConfigMap" {
		t.Errorf("protobuf: %v", got)
	}
	if got := normalized([]byte("{"), asJSON); !strings.Contains(got.(string), "cannot be read") {
		t.Errorf("no JSON: %v", got)
	}
	if got := normalized([]byte("ok"), "text/plain; charset=utf-8"); got != "ok" {
		t.Errorf("text: %v", got)
	}
}

func TestEvents(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer x" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", asJSON)
		_, _ = io.WriteString(w, `{"type":"ADDED","object":{"kind":"ConfigMap","metadata":{"name":"b"}}}
{"type":"ADDED","object":{"kind":"ConfigMap","metadata":{"name":"a"}}}
{"type":"BOOKMARK","object":{"kind":"ConfigMap","metadata":{"resourceVersion":"5"}}}
{"type":"BOOKMARK","object":{"kind":"ConfigMap","metadata":{"resourceVersion":"5","annotations":{"k8s.io/initial-events-end":"true"}}}}
`)
	}))
	defer srv.Close()
	s := server{url: srv.URL, client: srv.Client()}
	a, err := s.ask(t.Context(), request{path: "/x?watch=true"}, "Bearer x")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range a.Body.([]map[string]any) {
		meta := e["object"].(map[string]any)["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		got = append(got, e["type"].(string)+" "+name)
		if meta["resourceVersion"] != nil {
			t.Errorf("a bookmark's version is compared: %v", e)
		}
	}
	if want := []string{"BOOKMARK ", "ADDED a", "ADDED b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("events: %q", got)
	}
	if a, err = s.ask(t.Context(), request{path: "/x?watch=true"}, ""); err != nil || a.Code != http.StatusUnauthorized {
		t.Errorf("a refused watch: %+v %v", a, err)
	}
}

func TestForged(t *testing.T) {
	const token = "Bearer h.p.sAg-_"
	got := forged(token)
	if len(got) != len(token) || !strings.HasPrefix(got, "Bearer h.p.") || got == token {
		t.Error(got)
	}
}

// TestCases: names are what failures are found by, and a difference has its reason.
func TestCases(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range cases {
		if seen[c.name] {
			t.Errorf("two cases %q", c.name)
		}
		seen[c.name] = true
		for _, e := range []expected{c.online, c.offline} {
			if e != (expected{}) && (e.code == 0 || e.why == "") {
				t.Errorf("%s: %+v", c.name, e)
			}
		}
	}
}

func TestThroughCommand(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") }))
	defer srv.Close()
	pem, err := certutil.EncodeCertificates(srv.Certificate())
	if err != nil {
		t.Fatal(err)
	}
	ca := tunneltest.Write(t, t.TempDir(), "ca.crt", pem)
	t.Setenv("APIDIFF_TEST_PIPE", srv.Listener.Addr().String())
	s, err := throughCommand([]string{os.Args[0]}, ca)
	if err != nil {
		t.Fatal(err)
	}
	defer s.client.CloseIdleConnections()
	for range 2 {
		a, err := s.ask(t.Context(), request{path: "/"}, "")
		if err != nil || a.Body != "hello" {
			t.Fatalf("%+v %v", a, err)
		}
	}
	s, err = throughCommand([]string{filepath.Join(t.TempDir(), "none")}, ca)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ask(t.Context(), request{path: "/"}, ""); err == nil {
		t.Error("connected by a command that is not there")
	}
}

// TestCommandEnds: a connection ends with its command, also if nobody writes to it.
func TestCommandEnds(t *testing.T) {
	conn, err := dialCommand([]string{"true"})
	if err != nil {
		t.Fatal(err)
	}
	// The command may have ended by now.
	if err := conn.SetDeadline(time.Now().Add(20 * time.Second)); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Error(err)
	}
}

func TestPipeWithoutAServer(t *testing.T) {
	if err := pipe(tunneltest.FreeAddr(t), strings.NewReader(""), new(bytes.Buffer)); err == nil {
		t.Error("connected to nobody")
	}
}

func TestRunNeedsItsFlags(t *testing.T) {
	for _, args := range [][]string{{}, {"-edge-ca", "x"}, {"-via", "x"}, {"-edge-ca", "x", "-via", " "}, {"-edge-ca", "x", "-via", "x", "more"}} {
		if err := run(t.Context(), args, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "required") {
			t.Errorf("%q: %v", args, err)
		}
	}
}
