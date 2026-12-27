package agent

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/castore"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/kubeapi/offlinewrites"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

const joinEnv = "NODE_NAME=edge-1\nHUB_URL=wss://old/tunnel\nPOD_SIGNER=\nNO_PROXY=x\n"

// joinedHost is a host with what join.sh wrote.
type joinedHost struct {
	*host
	cas     CAFiles
	ca      string               // the one of all three files
	refuses func(Settings) error // returned by a trial
	tried   []Settings
	works   func(env string) bool // whether 2k8s-kube-api reaches the apiserver with it
	started string                // the node.env that it was started with
}

func newJoinedHost(t *testing.T, objs ...client.Object) *joinedHost {
	h := &joinedHost{host: newHost(t, nil, objs...), ca: string(tunneltest.NewCA(t, "old").PEM), works: func(string) bool { return true }}
	h.units = t.TempDir()
	if err := os.MkdirAll(filepath.Join(h.dir, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.write(filepath.Join(h.dir, "etc", "node.env"), joinEnv)
	path := func(name string) string { return h.write(filepath.Join(h.units, name), h.ca) }
	h.cas = CAFiles{Hub: path("hub"), Cluster: path("cluster"), Client: path("client")}
	h.started = h.env()
	return h
}

func (h *joinedHost) write(path, content string) string {
	h.t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		h.t.Fatal(err)
	}
	return path
}

func (h *joinedHost) env() string {
	b, _ := os.ReadFile(filepath.Join(h.dir, "etc", "node.env"))
	return string(b)
}

func (h *joinedHost) agent() *Agent {
	if h.wantSelf {
		h.started = h.env()
	}
	a := h.host.agent()
	a.UnitsDir, a.CAs = h.units, h.cas
	a.Try = func(_ context.Context, s Settings) error {
		h.tried = append(h.tried, s)
		if h.refuses != nil {
			return h.refuses(s)
		}
		return nil
	}
	a.Health = componentHealth(func(ctx context.Context, c Component) error {
		if c == KubeAPI && !h.works(h.started) {
			return errors.New("no way to the apiserver")
		}
		return h.Healthy(ctx, c)
	})
	return a
}

func (h *joinedHost) settle() {
	h.t.Helper()
	for range 6 {
		if err := h.agent().Reconcile(h.t.Context()); err != nil {
			h.t.Fatal(err)
		}
		if !h.wantSelf {
			return
		}
	}
	h.t.Fatal("the agent keeps restarting itself")
}

func (h *joinedHost) annotation() string { return h.node().Annotations[edgev1.AnnotationSettings] }

func (h *joinedHost) condition(reason, says string) {
	h.t.Helper()
	c := nodes.Condition(h.node(), edgev1.ConditionEdgeSoftwareCurrent)
	if c == nil || c.Reason != reason || !strings.Contains(c.Message, says) {
		h.t.Fatalf("condition %+v, want %s %q", c, reason, says)
	}
}

func (h *joinedHost) publish(namespace, name string, data map[string]string) {
	h.t.Helper()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	_ = h.c.Delete(h.t.Context(), cm)
	cm.Data = data
	if err := h.c.Create(h.t.Context(), cm); err != nil {
		h.t.Fatal(err)
	}
}

func (h *joinedHost) set(data map[string]string) {
	h.t.Helper()
	h.publish(ConfigNamespace, edgev1.NodeSettingsName, data)
}

func TestSettingsApplied(t *testing.T) {
	h := newJoinedHost(t)
	h.settle()
	first := h.annotation()
	if h.env() != joinEnv || len(h.tried) > 0 || first == "" {
		t.Fatalf("with no settings: tried %v, annotation %q, node.env\n%s", h.tried, first, h.env())
	}

	h.set(map[string]string{"hub-url": "wss://new/tunnel", "releases-url": "https://mirror.example"})
	h.settle()
	if want := "NODE_NAME=edge-1\nHUB_URL=wss://new/tunnel\nPOD_SIGNER=\nNO_PROXY=x\nRELEASES_URL=https://mirror.example\n"; h.env() != want || h.started != want {
		t.Errorf("node.env\n%s", h.env())
	}
	if len(h.tried) != 1 || h.tried[0].HubURL != "wss://new/tunnel" || h.tried[0].HubCA != nil || h.tried[0].ClusterCA != nil || h.tried[0].ClientCA != nil {
		t.Errorf("tried %+v", h.tried)
	}
	if st, _ := os.Stat(filepath.Join(h.dir, "etc", "node.env")); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %s", st.Mode())
	}
	if got := strings.Join(h.restarts, ","); got != "2k8s-kube-api.service" {
		t.Errorf("restarts %s", got)
	}
	if a := h.annotation(); a == "" || a == first {
		t.Errorf("annotation %q, before %q", a, first)
	}
	h.condition(edgev1.ReasonCurrent, "")

	h.set(nil) // the node keeps what it has
	h.settle()
	if !strings.Contains(h.env(), "wss://new/") || len(h.tried) != 1 {
		t.Errorf("node.env\n%s", h.env())
	}
}

// TestPublishedCAs: each comes from its own ConfigMap, and the same certificates written otherwise are no change.
func TestPublishedCAs(t *testing.T) {
	h := newJoinedHost(t)
	next := string(tunneltest.NewCA(t, "next").PEM)
	h.publish(ConfigNamespace, castore.HubCA, map[string]string{"ca.crt": h.ca + "\n"})
	h.settle()
	if len(h.tried) > 0 {
		t.Fatal("the same CA was tried")
	}
	h.publish(ConfigNamespace, "kube-root-ca.crt", map[string]string{"ca.crt": h.ca + next})
	h.publish("kube-system", "extension-apiserver-authentication", map[string]string{"client-ca-file": next + h.ca})
	h.settle()
	read := func(path string) string { b, _ := os.ReadFile(path); return string(b) }
	if read(h.cas.Hub) != h.ca || read(h.cas.Cluster) != h.ca+next || read(h.cas.Client) != next+h.ca {
		t.Error("not the published CAs")
	}
	if len(h.tried) != 2 || string(h.tried[0].ClusterCA) != h.ca+next || string(h.tried[1].ClientCA) != next+h.ca {
		t.Errorf("tried %+v", h.tried)
	}
}

func TestCAsAreReadOnceAnHour(t *testing.T) {
	h := newJoinedHost(t)
	a := h.agent()
	pass := func() {
		t.Helper()
		if err := a.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	h.publish(ConfigNamespace, castore.HubCA, map[string]string{"ca.crt": string(tunneltest.NewCA(t, "next").PEM)})
	pass()
	if a.restarting {
		t.Fatal("read again at once")
	}
	h.clk.Step(caPeriod)
	pass()
	if !a.restarting {
		t.Fatal("not read again")
	}
}

func TestSettingsRefused(t *testing.T) {
	h := newJoinedHost(t)
	h.refuses = func(Settings) error { return errors.New("nobody there") }
	h.set(map[string]string{"hub-url": "wss://new/tunnel"})
	h.settle()
	h.settle()
	h.condition(edgev1.ReasonConfigInvalid, "these are not applied here: nobody there")
	if h.env() != joinEnv || len(h.restarts) > 0 || len(h.tried) != 2 || h.annotation() != "" {
		t.Errorf("restarts %v, tried %d, annotation %q, node.env\n%s", h.restarts, len(h.tried), h.annotation(), h.env())
	}
	h.refuses = nil
	h.settle()
	h.condition(edgev1.ReasonCurrent, "")

	for _, data := range []map[string]string{{"hub-url": ""}, {"hub-url": "wss://"}, {"hub-url": "https://x"}, {"pod-signer": "a\nHTTPS_PROXY=x"}, {"releases-url": "http://x"}, {"pod-signer": `a"`}} {
		before := h.env()
		h.set(data)
		h.settle()
		h.condition(edgev1.ReasonConfigInvalid, "ConfigMap 2k8s-edge/node-settings: ")
		if h.env() != before {
			t.Errorf("%v was applied", data)
		}
	}
}

func TestSettingsRolledBack(t *testing.T) {
	h := newJoinedHost(t)
	h.works = func(env string) bool { return !strings.Contains(env, "bad") }
	h.set(map[string]string{"pod-signer": "bad"})
	h.settle()
	h.condition(edgev1.ReasonConfigRolledBack, "the cluster's settings do not work: 2k8s-kube-api: ")
	if h.env() != joinEnv || h.started != joinEnv || h.timer != nil {
		t.Errorf("timer %v, node.env\n%s", h.timer, h.env())
	}
	n := len(h.restarts)
	h.settle()
	if len(h.restarts) != n {
		t.Error("tried again at once")
	}
	h.condition(edgev1.ReasonConfigRolledBack, "")
	h.set(map[string]string{"pod-signer": "good"})
	h.settle()
	h.condition(edgev1.ReasonCurrent, "")
	if !strings.Contains(h.env(), "POD_SIGNER=good\n") {
		t.Errorf("node.env\n%s", h.env())
	}
}

// TestSettingsApart: what is wrong or does not work does not keep the rest from a node.
func TestSettingsApart(t *testing.T) {
	h := newJoinedHost(t)
	next := string(tunneltest.NewCA(t, "next").PEM)
	h.refuses = func(s Settings) error {
		if s.HubURL != "" {
			return errors.New("no hub at " + s.HubURL)
		}
		if s.ClusterCA != nil {
			return errors.New("not the apiserver's")
		}
		return nil
	}
	h.set(map[string]string{"hub-url": "wss://bad/tunnel", "releases-url": "http://x", "pod-signer": "a.example/b"})
	h.publish(ConfigNamespace, castore.HubCA, map[string]string{"ca.crt": next})
	h.publish(ConfigNamespace, "kube-root-ca.crt", map[string]string{"ca.crt": next})
	h.publish("kube-system", "extension-apiserver-authentication", map[string]string{"client-ca-file": "garbage"})
	h.settle()
	for _, says := range []string{"no hub at wss://bad/tunnel", "releases-url http://x is not", "not the apiserver's", "extension-apiserver-authentication"} {
		h.condition(edgev1.ReasonConfigInvalid, says)
	}
	if want := strings.Replace(joinEnv, "POD_SIGNER=", "POD_SIGNER=a.example/b", 1); h.env() != want || h.started != want {
		t.Errorf("node.env\n%s", h.env())
	}
	for path, want := range map[string]string{h.cas.Hub: next, h.cas.Cluster: h.ca, h.cas.Client: h.ca} {
		if b, _ := os.ReadFile(path); string(b) != want {
			t.Errorf("%s has another CA", path)
		}
	}
	if h.annotation() != "" {
		t.Error("reports that it has all")
	}
	n := len(h.restarts)
	h.settle()
	if len(h.restarts) != n {
		t.Errorf("restarts %v", h.restarts)
	}
}

// TestHubURLAndCA: each of the two counts without the other, if they do not work together.
func TestHubURLAndCA(t *testing.T) {
	for _, c := range []struct{ url, ca, says string }{
		{"wss://new/tunnel", "", ""},
		{"wss://bad/tunnel", "", "no hub at wss://bad/tunnel"},
		{"wss://new/tunnel", "wrong", "not the hubs'"},
		{"wss://bad/tunnel", "wrong", "no hub at wss://bad/tunnel"},
	} {
		h := newJoinedHost(t)
		h.refuses = func(s Settings) error {
			if strings.Contains(s.HubURL, "bad") {
				return errors.New("no hub at " + s.HubURL)
			}
			if strings.Contains(string(s.HubCA), "wrong") {
				return errors.New("not the hubs'")
			}
			return nil
		}
		next := c.ca + "\n" + string(tunneltest.NewCA(t, "next").PEM)
		h.set(map[string]string{"hub-url": c.url})
		h.publish(ConfigNamespace, castore.HubCA, map[string]string{"ca.crt": next})
		h.settle()
		b, _ := os.ReadFile(h.cas.Hub)
		if strings.Contains(h.env(), c.url) == strings.Contains(c.url, "bad") || (string(b) == next) == (c.ca == "wrong") {
			t.Errorf("%+v: node.env\n%s", c, h.env())
		}
		reason := edgev1.ReasonConfigInvalid
		if c.says == "" {
			reason = edgev1.ReasonCurrent
		}
		h.condition(reason, c.says)
	}
}

// TestSettingsHalfWritten: the power fails between two files.
func TestSettingsHalfWritten(t *testing.T) {
	h := newJoinedHost(t)
	env, next := filepath.Join(h.dir, "etc", "node.env"), string(tunneltest.NewCA(t, "next").PEM)
	st := &state{Pending: &pending{Component: NodeSettings, Files: "x", Before: map[string][]byte{env: []byte(joinEnv), h.cas.Hub: []byte(h.ca)}}}
	if err := h.agent().saveState(st); err != nil {
		t.Fatal(err)
	}
	h.write(h.cas.Hub, next)
	h.settle()
	if b, _ := os.ReadFile(h.cas.Hub); string(b) != h.ca || h.env() != joinEnv {
		t.Error("not as before")
	}
	h.condition(edgev1.ReasonCurrent, "")
}

// TestSettingsHidden: a refusal to show the settings is not the same as none.
func TestSettingsHidden(t *testing.T) {
	h := newJoinedHost(t)
	h.settle()
	had, hidden := h.annotation(), true
	h.setNode(func(n *corev1.Node) { delete(n.Annotations, edgev1.AnnotationSettings) })
	h.c = interceptor.NewClient(h.c, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if hidden && key.Name == "extension-apiserver-authentication" {
			return apierrors.NewForbidden(corev1.Resource("configmaps"), key.Name, errors.New("no right"))
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	a := h.agent()
	for _, want := range []string{"", had} {
		if err := a.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := h.annotation(); got != want {
			t.Errorf("annotation %q, want %q", got, want)
		}
		h.condition(edgev1.ReasonCurrent, "")
		hidden = false
	}
}

// TestFailureWhileHidden: what is hidden does not end the tries, nor keep a failure that is gone.
func TestFailureWhileHidden(t *testing.T) {
	h := newJoinedHost(t)
	h.works = func(env string) bool { return !strings.Contains(env, "bad") }
	h.c = interceptor.NewClient(h.c, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if key.Name == "extension-apiserver-authentication" {
			return apierrors.NewForbidden(corev1.Resource("configmaps"), key.Name, errors.New("no right"))
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	h.set(map[string]string{"pod-signer": "bad"})
	h.settle()
	h.condition(edgev1.ReasonConfigRolledBack, "")
	h.set(map[string]string{"pod-signer": "good"})
	h.settle()
	if h.env() != joinEnv {
		t.Errorf("tried again at once:\n%s", h.env())
	}
	h.clk.Step(filesRetry)
	h.settle()
	h.condition(edgev1.ReasonCurrent, "")
	if !strings.Contains(h.env(), "POD_SIGNER=good\n") || h.annotation() != "" {
		t.Errorf("annotation %q, node.env\n%s", h.annotation(), h.env())
	}

	h.set(map[string]string{"pod-signer": "bad-again"})
	h.settle()
	h.condition(edgev1.ReasonConfigRolledBack, "")
	h.set(map[string]string{"pod-signer": "good"})
	h.settle()
	h.condition(edgev1.ReasonCurrent, "")
}

// TestDamagedCA: the parser leaves such a block out, and the node would count as one that has the new CA.
func TestDamagedCA(t *testing.T) {
	ca := string(tunneltest.NewCA(t, "new").PEM)
	for name, damaged := range map[string]string{
		"no end":     ca[:len(ca)/2],
		"bad base64": strings.Replace(ca, "MII", "M!I", 1),
		"no begin":   ca[strings.Index(ca, "\n")+1:],
	} {
		h := newJoinedHost(t)
		h.publish(ConfigNamespace, "kube-root-ca.crt", map[string]string{"ca.crt": h.ca + damaged})
		h.settle()
		h.condition(edgev1.ReasonConfigInvalid, "can be read")
		if b, _ := os.ReadFile(h.cas.Cluster); string(b) != h.ca || h.annotation() != "" || len(h.tried) > 0 {
			t.Errorf("%s: annotation %q, tried %v, file\n%s", name, h.annotation(), h.tried, b)
		}
	}
}

func TestTempFilesRemoved(t *testing.T) {
	h := newJoinedHost(t)
	var left []string
	for _, dir := range []string{filepath.Join(h.dir, "bin"), filepath.Join(h.dir, "etc"), filepath.Dir(h.cas.Hub)} {
		left = append(left, h.write(filepath.Join(dir, ".tmp-1"), "secret"))
	}
	h.agent().removeTemp(t.Context())
	for _, f := range left {
		if _, err := os.Stat(f); err == nil {
			t.Errorf("%s is left", f)
		}
	}
	if h.env() != joinEnv {
		t.Error("node.env is gone")
	}
}

// TestSettingsUndoneByTheTimer: 2k8s-kube-api does not start with them, or never says that it works.
func TestSettingsUndoneByTheTimer(t *testing.T) {
	h := newJoinedHost(t)
	h.set(map[string]string{"pod-signer": "bad"})
	if err := h.agent().Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.env(), "bad") || h.timer == nil {
		t.Fatalf("timer %v, node.env\n%s", h.timer, h.env())
	}
	h.wantSelf = false
	if err := h.agent().RollbackSelf(t.Context()); err != nil {
		t.Fatal(err)
	}
	if h.env() != joinEnv || !h.wantSelf || h.timer != nil {
		t.Errorf("restart %t, timer %v, node.env\n%s", h.wantSelf, h.timer, h.env())
	}
	h.settle()
	h.condition(edgev1.ReasonConfigRolledBack, "not healthy in time")
}

// TestSettingsWithoutTheFiles: they are the way to the hub, also where the units cannot be written.
func TestSettingsWithoutTheFiles(t *testing.T) {
	h := newJoinedHost(t)
	h.set(map[string]string{"hub-url": "wss://new/tunnel"})
	a := h.agent()
	a.Files = brokenFS{}
	if err := a.Reconcile(t.Context()); !errors.Is(err, fs.ErrPermission) {
		t.Fatal(err)
	}
	if !strings.Contains(h.env(), "wss://new/tunnel") {
		t.Errorf("node.env\n%s", h.env())
	}
}

type brokenFS struct{}

func (brokenFS) Open(string) (fs.File, error)          { return nil, fs.ErrPermission }
func (brokenFS) ReadDir(string) ([]fs.DirEntry, error) { return []fs.DirEntry{brokenEntry{}}, nil }

type brokenEntry struct{ fs.DirEntry }

func (brokenEntry) Name() string { return "kubelet.service" }

func TestSetVariables(t *testing.T) {
	for _, c := range []struct{ env, want string }{
		{"A=1\nHUB_URL=a\n", "A=1\nHUB_URL=x\n"},
		{"HUB_URL=a\nA=1\nHUB_URL=b", "HUB_URL=x\nA=1\n"},
		{"A=1", "A=1\nHUB_URL=x\n"},
		{"", "HUB_URL=x\n"},
	} {
		if got := string(setVariables([]byte(c.env), map[string]string{"HUB_URL": "x"})); got != c.want {
			t.Errorf("%q: %q", c.env, got)
		}
		if got := string(setVariables([]byte(c.env), nil)); got != c.env {
			t.Errorf("%q changed to %q", c.env, got)
		}
	}
}

// TestSettingsInterrupted cuts the power at each step.
func TestSettingsInterrupted(t *testing.T) {
	for _, value := range []string{"good", "bad"} {
		for n := 1; ; n++ {
			h := newJoinedHost(t)
			h.works = func(env string) bool { return !strings.Contains(env, "bad") }
			h.set(map[string]string{"pod-signer": value})
			steps := 0
			step := func() {
				if steps++; steps == n {
					panic(crash{})
				}
			}
			for range 10 {
				a := h.agent()
				a.Systemd, a.saved = cutSystemd{h.host, step}, step
				func() {
					defer func() {
						if r := recover(); r != nil {
							if r != any(crash{}) {
								panic(r)
							}
							h.timer, h.wantSelf = nil, true
						}
					}()
					if err := a.Reconcile(t.Context()); err != nil {
						t.Fatal(err)
					}
				}()
			}
			if h.started != h.env() || strings.Contains(h.env(), "POD_SIGNER=good\n") != (value == "good") || strings.Contains(h.env(), "bad") || h.timer != nil {
				t.Fatalf("%s, cut at step %d: timer %v, started with\n%snode.env\n%s", value, n, h.timer, h.started, h.env())
			}
			if steps < n {
				if n < 7 {
					t.Fatalf("only %d steps", steps)
				}
				break
			}
		}
	}
}

func TestNoSettingsHere(t *testing.T) {
	h := newJoinedHost(t)
	h.set(map[string]string{"hub-url": "wss://new/tunnel"})
	if err := os.Remove(filepath.Join(h.dir, "etc", "node.env")); err != nil {
		t.Fatal(err)
	}
	h.settle()
	h.condition(edgev1.ReasonCurrent, "")
	if h.env() != "" || len(h.tried) > 0 {
		t.Error("applied where join.sh was not")
	}
}

// TestSettingsBeforeVersions: a mirror may be what a download needs.
func TestSettingsBeforeVersions(t *testing.T) {
	h := newJoinedHost(t)
	h.fetchErr = errors.New("no way to the releases")
	h.setNode(func(n *corev1.Node) {
		maps.Copy(n.Annotations, map[string]string{edgev1.AnnotationTargetVersion: nodes.Encode(newTarget)})
	})
	h.set(map[string]string{"releases-url": "https://mirror.example"})
	h.settle()
	if !strings.Contains(h.env(), "RELEASES_URL=https://mirror.example\n") {
		t.Errorf("node.env\n%s", h.env())
	}
}

func TestOfflineWritesSetting(t *testing.T) {
	const good = "enabled: [a]\npresets: {a: {podAnnotations: [a.example/x]}}\n"
	h := newJoinedHost(t)
	file := func() string {
		b, _ := os.ReadFile(offlinewrites.File(h.dir))
		return string(b)
	}
	h.set(map[string]string{"offline-writes": ""})
	h.settle()
	if file() != "" || h.env() != joinEnv || h.annotation() == "" {
		t.Errorf("nothing enabled: %q", file())
	}
	h.set(map[string]string{"offline-writes": good})
	h.settle()
	h.condition(edgev1.ReasonCurrent, "")
	if file() != good || h.env() != joinEnv {
		t.Errorf("%q, node.env\n%s", file(), h.env())
	}
	h.set(map[string]string{"offline-writes": "enabled: [other]"})
	h.settle()
	h.condition(edgev1.ReasonConfigInvalid, `offline-writes: "other" is enabled, but not among the presets`)
	if file() != good {
		t.Errorf("a bad one replaced it: %q", file())
	}
	h.set(map[string]string{})
	h.settle()
	h.condition(edgev1.ReasonCurrent, "")
	if file() != good {
		t.Errorf("a missing key changed it: %q", file())
	}
}

func TestOfflineWritesRolledBack(t *testing.T) {
	h := newJoinedHost(t)
	h.works = func(env string) bool { return !strings.Contains(env, "bad") }
	h.set(map[string]string{"offline-writes": "enabled: []", "pod-signer": "bad"})
	h.settle()
	h.condition(edgev1.ReasonConfigRolledBack, "")
	if _, err := os.Stat(offlinewrites.File(h.dir)); !os.IsNotExist(err) {
		t.Errorf("the file was not there before: %v", err)
	}
	h.set(map[string]string{"offline-writes": "enabled: [none]", "pod-signer": "good"})
	h.settle()
	h.condition(edgev1.ReasonConfigInvalid, "offline-writes")
	if !strings.Contains(h.env(), "POD_SIGNER=good\n") {
		t.Errorf("a bad config keeps the rest away:\n%s", h.env())
	}
}
