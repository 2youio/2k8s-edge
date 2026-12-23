package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// TestRestartSoonIsStoppedToo: the restart of the agent's own unit ends its systemctl.
func TestRestartSoonIsStoppedToo(t *testing.T) {
	for script, want := range map[string]string{"kill -TERM $$": "", "kill -KILL $$": "killed", "exit 1": "exit status 1", ":": ""} {
		ctx, cancel := context.WithCancel(t.Context())
		asked := 0
		s := Systemctl{Run: func(ctx context.Context, _ string, args ...string) (string, error) {
			if args[0] != "restart" {
				return "", nil
			}
			asked++
			cancel() // the agent has the signal first
			return runner(nil).run(ctx, "sh", "-c", script)
		}}
		err := s.RestartSoon(ctx, "a.service")
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", script, err, want)
		}
		if err := s.RestartSoon(ctx, "a.service"); !errors.Is(err, context.Canceled) || asked != 1 {
			t.Errorf("a unit that is being stopped: %v, asked for %d restarts", err, asked)
		}
	}
}

func TestSystemctl(t *testing.T) {
	var calls []string
	out, fail := "", error(nil)
	s := Systemctl{Run: func(_ context.Context, name string, args ...string) (string, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return out, fail
	}}
	ctx := t.Context()
	for _, tc := range []struct {
		do   func() error
		want string
	}{
		{func() error { return s.Restart(ctx, "kubelet.service") },
			"systemctl reset-failed kubelet.service|systemctl restart kubelet.service"},
		{func() error { return s.RestartSoon(ctx, "a.service") },
			"systemctl reset-failed a.service|systemctl restart --no-block a.service"},
		{func() error { return s.Reload(ctx) }, "systemctl daemon-reload"},
		{func() error { return s.RunAfter(ctx, "back", 5*time.Minute, "/bin/x", "rollback") },
			"systemctl stop back.timer|systemd-run --unit=back --on-active=300s --timer-property=AccuracySec=1s --collect -- /bin/x rollback"},
	} {
		calls = nil
		if err := tc.do(); err != nil || strings.Join(calls, "|") != tc.want {
			t.Errorf("got %q, %v; want %q", strings.Join(calls, "|"), err, tc.want)
		}
	}
	out = "failed\n"
	if failed, err := s.Failed(ctx, "kubelet.service"); !failed || err != nil {
		t.Error("failed unit not seen")
	}
	out = "activating\n"
	if failed, _ := s.Failed(ctx, "kubelet.service"); failed {
		t.Error("starting unit reported as failed")
	}
	out, fail = "Failed to stop back.timer: Unit back.timer not loaded.", errors.New("exit status 5")
	if err := s.Cancel(ctx, "back"); err != nil {
		t.Errorf("no timer to cancel: %v", err)
	}
	out = "Access denied"
	if s.Cancel(ctx, "back") == nil || s.RunAfter(ctx, "back", time.Second, "x") == nil {
		t.Error("error lost")
	}
}

func TestLongOutputIsCut(t *testing.T) {
	_, err := runner(nil).run(t.Context(), "sh", "-c", `echo first; head -c 100000 /dev/zero | tr '\0' '\377'; echo last; exit 1`)
	if err == nil || len(err.Error()) > 1200 || !utf8.ValidString(err.Error()) || !strings.Contains(err.Error(), ": first") || !strings.HasSuffix(err.Error(), "last") {
		t.Errorf("%.2000q", fmt.Sprint(err))
	}
	h := newHost(t, nil)
	n := h.node()
	if err := h.agent().setCondition(t.Context(), n, corev1.ConditionFalse, edgev1.ReasonInstallFailed, "why: "+strings.Repeat("é", 1<<20)); err != nil {
		t.Fatal(err)
	}
	if msg := nodes.Condition(h.node(), edgev1.ConditionEdgeSoftwareCurrent).Message; len(msg) > 4010 || !utf8.ValidString(msg) || !strings.HasPrefix(msg, "why: ") {
		t.Errorf("%d bytes", len(msg))
	}
}

func TestSystemctlRunsCommands(t *testing.T) {
	if out, err := runner(nil).run(t.Context(), "sh", "-c", "echo hi"); err != nil || out != "hi\n" {
		t.Fatalf("%q %v", out, err)
	}
	if _, err := runner(nil).run(t.Context(), "sh", "-c", "echo why; exit 3"); err == nil || !strings.Contains(err.Error(), "why") {
		t.Fatalf("error %v", err)
	}
}

func TestHTTPHealth(t *testing.T) {
	code := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = w.Write([]byte("syncloop"))
	}))
	h := HTTPHealth{Client: srv.Client(), URLs: map[Component]string{Kubelet: srv.URL}}
	if err := h.Healthy(t.Context(), Kubelet); err != nil {
		t.Fatal(err)
	}
	code = http.StatusInternalServerError
	if err := h.Healthy(t.Context(), Kubelet); err == nil || !strings.Contains(err.Error(), "syncloop") {
		t.Fatalf("error %v", err)
	}
	if h.Healthy(t.Context(), KubeAPI) == nil {
		t.Fatal("no URL, but healthy")
	}
	srv.Close()
	if h.Healthy(t.Context(), Kubelet) == nil {
		t.Fatal("server gone, but healthy")
	}
}

func TestHTTPHealthOfAHungComponent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hung := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}
		h := HTTPHealth{Client: hung, URLs: map[Component]string{Kubelet: "http://kubelet"}}
		if err := h.Healthy(t.Context(), Kubelet); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error %v", err)
		}
	})
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
